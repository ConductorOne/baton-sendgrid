package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conductorone/baton-sendgrid/pkg/config"
	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/cli"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// pagedSendGrid is an httptest SendGrid API that returns pageSize items per
// list page whatever limit the client sends, so a real client walks several
// offset pages. It logs every request.
type pagedSendGrid struct {
	pageSize       int
	scopes         []string
	parent         []string
	subusers       []string
	subTeammates   map[string][]string
	teammateScopes map[string][]string // "on-behalf-of/username" -> scopes; missing is a 404
	// failStatus answers a logged request line with this status instead.
	failStatus map[string]int
	// failOnce answers a logged request line with this status the first time
	// only, with failHeader set.
	failOnce   map[string]int
	failHeader http.Header

	mu       sync.Mutex
	requests []string
}

func (a *pagedSendGrid) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	obo := r.Header.Get(sgclient.OnBehalfOfHeaderName)
	line := r.Method + " " + r.URL.Path
	if obo != "" {
		line += " obo=" + obo
	}
	if offset := r.URL.Query().Get("offset"); offset != "" {
		line += " offset=" + offset
	}
	a.mu.Lock()
	a.requests = append(a.requests, line)
	code, failing := a.failStatus[line]
	if once, ok := a.failOnce[line]; ok {
		delete(a.failOnce, line)
		code, failing = once, true
		for k, v := range a.failHeader {
			w.Header()[k] = v
		}
	}
	a.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	if failing {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"errors":[{"field":null,"message":"failed"}]}`))
		return
	}

	write := func(v any) {
		_ = json.NewEncoder(w).Encode(v)
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case path == "v3/scopes":
		write(map[string]any{"scopes": a.scopes})
	case path == "v3/subusers":
		var page []map[string]any
		for i, username := range a.page(a.subusers, r) {
			page = append(page, map[string]any{"id": i + 1, "username": username, "email": username + "@example.com"})
		}
		if page == nil {
			page = []map[string]any{}
		}
		write(page)
	case path == "v3/teammates":
		list := a.parent
		if obo != "" {
			list = a.subTeammates[obo]
		}
		page := []map[string]any{}
		for _, username := range a.page(list, r) {
			page = append(page, map[string]any{"username": username, "email": username + "@example.com"})
		}
		write(map[string]any{"result": page})
	case strings.HasPrefix(path, "v3/teammates/"):
		username := strings.TrimPrefix(path, "v3/teammates/")
		scopes, ok := a.teammateScopes[obo+"/"+username]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"field":null,"message":"teammate does not exist"}]}`))
			return
		}
		write(map[string]any{"username": username, "scopes": scopes})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *pagedSendGrid) page(items []string, r *http.Request) []string {
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	if offset >= len(items) {
		return nil
	}
	return items[offset:min(offset+a.pageSize, len(items))]
}

func (a *pagedSendGrid) drainRequests() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	rv := a.requests
	a.requests = nil
	return rv
}

// newPagedSendGrid serves five parent teammates and three subusers, two per
// page. Off-catalog scopes sit on the second parent teammate page and on the
// second teammate page of the subuser listed on the second subuser page.
// zz.dup.read is held on two parent pages and under a subuser.
func newPagedSendGrid() *pagedSendGrid {
	return &pagedSendGrid{
		pageSize: 2,
		scopes:   []string{"mail.send", "zz.live.read", "ui.provision"},
		parent:   []string{"p1", "p2", "p3", "p4", "p5"},
		subusers: []string{"s1", "s2", "s3"},
		subTeammates: map[string][]string{
			"s1": {"p1", "a1"},
			"s3": {"p2", "b1", "b2", "b3"},
		},
		teammateScopes: map[string][]string{
			"/p1":   {"mail.send", "2fa_exempt"},
			"/p2":   {"mail.send"},
			"/p3":   {"zz.parent.page2.read", "zz.dup.read"},
			"/p4":   {"mail.send"},
			"/p5":   {"zz.dup.read", "billing.read"},
			"s1/a1": {"mail.send", "zz.dup.read"},
			"s3/b1": {"mail.send"},
			"s3/b2": {"alerts.read"},
			"s3/b3": {"zz.sub.page2.read"},
		},
	}
}

type scopeListCall struct {
	token    string
	requests []string
	scopes   []string
	next     string
	err      error
}

type scopeWalkOpts struct {
	// retries is how many times in a row a failed call is made again with the
	// same page token, as the syncer does on Unavailable.
	retries int
	// repeat makes every successful call a second time with the same page
	// token and requires the same result.
	repeat bool
}

// walkScopeList drives List through a real client against api, as the syncer
// does, and records the requests and resources of every call.
func walkScopeList(t *testing.T, api *pagedSendGrid, ignoreSubusers, skipTeammates bool) ([]scopeListCall, error) {
	t.Helper()
	return walkScopeListWith(t, api, ignoreSubusers, skipTeammates, scopeWalkOpts{})
}

func walkScopeListWith(t *testing.T, api *pagedSendGrid, ignoreSubusers, skipTeammates bool, opts scopeWalkOpts) ([]scopeListCall, error) {
	t.Helper()

	ctx, client := newPagedClient(t, api)
	return walkScopeBuilder(t, ctx, api, newScopeBuilder(client, ignoreSubusers, skipTeammates), opts)
}

func newPagedClient(t *testing.T, api *pagedSendGrid) (context.Context, *sgclient.SendGridClient) {
	t.Helper()

	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
	client, err := sgclient.NewClient(ctx, srv.URL, "test-api-key")
	require.NoError(t, err)
	return ctx, client
}

func walkScopeBuilder(t *testing.T, ctx context.Context, api *pagedSendGrid, sb *scopeBuilder, opts scopeWalkOpts) ([]scopeListCall, error) {
	t.Helper()

	session := newFakeSessionStore()
	list := func(token string) scopeListCall {
		rv, results, err := sb.List(ctx, nil, rs.SyncOpAttrs{PageToken: pagination.Token{Token: token}, Session: session})
		call := scopeListCall{token: token, requests: api.drainRequests(), err: err}
		if err != nil {
			return call
		}
		for _, r := range rv {
			call.scopes = append(call.scopes, r.Id.Resource)
		}
		call.next = results.NextPageToken
		return call
	}

	var calls []scopeListCall
	token := ""
	failures := 0
	for range 100 {
		call := list(token)
		calls = append(calls, call)
		if call.err != nil {
			if failures == opts.retries {
				return calls, call.err
			}
			failures++
			continue
		}
		failures = 0
		if opts.repeat {
			again := list(token)
			require.NoError(t, again.err, "repeated call with token %q", token)
			require.Equal(t, call.scopes, again.scopes, "repeated call with token %q", token)
			require.Equal(t, call.next, again.next, "repeated call with token %q", token)
		}
		if call.next == "" {
			return calls, nil
		}
		require.NotEqual(t, token, call.next, "next page token did not change")
		token = call.next
	}
	t.Fatal("scopeBuilder.List did not terminate within 100 pages")
	return nil, nil
}

// walkCatalog returns every scope a walk emitted.
func walkCatalog(calls []scopeListCall) map[string]struct{} {
	catalog := make(map[string]struct{})
	for _, c := range calls {
		for _, s := range c.scopes {
			catalog[s] = struct{}{}
		}
	}
	return catalog
}

func listRequests(requests []string) []string {
	var rv []string
	for _, r := range requests {
		if strings.HasPrefix(r, "GET /v3/teammates ") || r == "GET /v3/teammates" || strings.HasPrefix(r, "GET /v3/subusers") {
			rv = append(rv, r)
		}
	}
	return rv
}

func callWithRequest(t *testing.T, calls []scopeListCall, request string) scopeListCall {
	t.Helper()
	for _, c := range calls {
		if slices.Contains(c.requests, request) {
			return c
		}
	}
	t.Fatalf("no List call made %q", request)
	return scopeListCall{}
}

// TestScopeList_OneVendorPagePerCall walks the catalog through the real client
// and proves each List call reads one vendor list page and only that page's
// teammates, that off-catalog scopes on later parent and subuser pages become
// scope resources, and that the page token carries only cursor state.
func TestScopeList_OneVendorPagePerCall(t *testing.T) {
	api := newPagedSendGrid()
	calls, err := walkScopeList(t, api, false, false)
	require.NoError(t, err)

	// The first call is the catalog page alone, and it continues.
	require.Equal(t, []string{"GET /v3/scopes"}, calls[0].requests)
	require.NotEmpty(t, calls[0].next, "the teammate walk must continue on later pages")

	catalog := make(map[string]int)
	sawEmptyContinuation := false
	for i, c := range calls {
		require.LessOrEqual(t, len(listRequests(c.requests)), 1, "call %d read more than one vendor list page: %v", i, c.requests)
		require.LessOrEqual(t, len(c.requests)-len(listRequests(c.requests)), api.pageSize, "call %d read teammates beyond its page: %v", i, c.requests)
		require.Less(t, len(c.next), 200, "call %d page token carries more than cursor state: %s", i, c.next)
		if len(c.scopes) == 0 && c.next != "" {
			sawEmptyContinuation = true
		}
		for _, s := range c.scopes {
			catalog[s]++
		}
	}
	require.True(t, sawEmptyContinuation, "a call with no new scopes must still continue the walk")

	// Off-catalog scopes on later pages are emitted by the call reading them.
	require.Contains(t, callWithRequest(t, calls, "GET /v3/teammates offset=2").scopes, "zz.parent.page2.read")
	require.Contains(t, callWithRequest(t, calls, "GET /v3/teammates obo=s3 offset=2").scopes, "zz.sub.page2.read")
	require.Equal(t, []string{"GET /v3/subusers offset=2"}, callWithRequest(t, calls, "GET /v3/subusers offset=2").requests)

	// Every grantable scope a teammate holds is in the catalog; flags are not.
	for _, scopes := range api.teammateScopes {
		for _, s := range scopes {
			if isTeammateNonGrantScope(Scope(s)) {
				require.NotContains(t, catalog, s)
				continue
			}
			require.Contains(t, catalog, s)
		}
	}
	require.Contains(t, catalog, "zz.live.read")
	require.NotContains(t, catalog, "ui.provision")
	for scope := range SendGridScopes {
		require.Equal(t, 1, catalog[string(scope)], "floor scope %s is emitted once, on the first page", scope)
	}
	require.Equal(t, 3, catalog["zz.dup.read"], "a scope held on three pages is emitted by each; the store keeps one row")
	require.Len(t, catalog, len(SendGridScopes)+4)

	// Each URL is requested once, parent-scope teammates are never re-read on
	// behalf of a subuser, and subuser s2 (no teammates) costs one list call.
	var all []string
	for _, c := range calls {
		all = append(all, c.requests...)
	}
	seen := make(map[string]bool)
	for _, r := range all {
		require.False(t, seen[r], "request repeated: %s", r)
		seen[r] = true
	}
	require.NotContains(t, all, "GET /v3/teammates/p1 obo=s1")
	require.NotContains(t, all, "GET /v3/teammates/p2 obo=s3")
	require.Contains(t, all, "GET /v3/teammates obo=s2 offset=0")
}

// TestScopeList_TeammatesNotSyncedMakesNoTeammateCalls proves the catalog
// skips the teammate and subuser walk when teammates are excluded from the
// sync: one List call, one GET /v3/scopes.
func TestScopeList_TeammatesNotSyncedMakesNoTeammateCalls(t *testing.T) {
	calls, err := walkScopeList(t, newPagedSendGrid(), false, true)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	require.Equal(t, []string{"GET /v3/scopes"}, calls[0].requests)
	require.Empty(t, calls[0].next)
	require.Contains(t, calls[0].scopes, "zz.live.read")
	require.NotContains(t, calls[0].scopes, "zz.parent.page2.read")
}

// TestScopeList_IgnoreSubusersMakesNoSubuserCalls proves the walk stops after
// the parent teammates when subusers are ignored.
func TestScopeList_IgnoreSubusersMakesNoSubuserCalls(t *testing.T) {
	calls, err := walkScopeList(t, newPagedSendGrid(), true, false)
	require.NoError(t, err)
	for _, c := range calls {
		for _, r := range c.requests {
			require.NotContains(t, r, "subusers")
			require.NotContains(t, r, "obo=")
		}
	}
	require.Contains(t, callWithRequest(t, calls, "GET /v3/teammates offset=2").scopes, "zz.parent.page2.read")
}

// TestScopeList_LaterPageErrorKeepsCode proves a failure on a later page fails
// that List call with the request's gRPC code, and that a 403 listing a later
// page of a subuser's teammates skips the rest of that subuser, as the
// teammate builder does.
func TestScopeList_LaterPageErrorKeepsCode(t *testing.T) {
	for line, want := range map[string]codes.Code{
		"GET /v3/teammates offset=2":  codes.Unavailable,
		"GET /v3/subusers offset=2":   codes.Unauthenticated,
		"GET /v3/teammates/b3 obo=s3": codes.Unavailable,
	} {
		api := newPagedSendGrid()
		api.failStatus = map[string]int{line: map[codes.Code]int{codes.Unavailable: http.StatusInternalServerError, codes.Unauthenticated: http.StatusUnauthorized}[want]}
		calls, err := walkScopeList(t, api, false, false)
		require.Error(t, err, line)
		require.Equal(t, want, status.Code(err), line)
		require.Greater(t, len(calls), 1, line)
	}

	api := newPagedSendGrid()
	api.failStatus = map[string]int{"GET /v3/teammates obo=s3 offset=2": http.StatusForbidden}
	calls, err := walkScopeList(t, api, false, false)
	require.NoError(t, err)
	catalog := make(map[string]struct{})
	for _, c := range calls {
		for _, s := range c.scopes {
			catalog[s] = struct{}{}
		}
	}
	require.Contains(t, catalog, "zz.parent.page2.read")
	require.NotContains(t, catalog, "zz.sub.page2.read", fmt.Sprintf("calls: %+v", calls))
}

// TestScopeList_TransientTeammateReadFailureRetriesPage proves a 503 or 429 on
// a sub-account teammate read fails the List call for that page with
// Unavailable, naming the subuser once and keeping the rate-limit details the
// syncer waits on, and that calling List again with the same page token
// completes the walk with the full catalog.
func TestScopeList_TransientTeammateReadFailureRetriesPage(t *testing.T) {
	clean, err := walkScopeList(t, newPagedSendGrid(), false, false)
	require.NoError(t, err)
	want := walkCatalog(clean)

	reset := strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10)
	for _, tc := range []struct {
		status    int
		header    http.Header
		rateLimit bool
	}{
		{status: http.StatusServiceUnavailable},
		{status: http.StatusTooManyRequests, header: http.Header{"X-Ratelimit-Limit": {"600"}, "X-Ratelimit-Remaining": {"0"}, "X-Ratelimit-Reset": {reset}}, rateLimit: true},
	} {
		const read = "GET /v3/teammates/a1 obo=s1"
		api := newPagedSendGrid()
		api.failOnce = map[string]int{read: tc.status}
		api.failHeader = tc.header

		calls, err := walkScopeListWith(t, api, false, false, scopeWalkOpts{retries: 1})
		require.NoError(t, err, tc.status)

		var failed []int
		for i, c := range calls {
			if c.err != nil {
				failed = append(failed, i)
			}
		}
		require.Len(t, failed, 1, tc.status)
		bad, retried := calls[failed[0]], calls[failed[0]+1]
		require.Contains(t, bad.requests, read, tc.status)
		require.Equal(t, codes.Unavailable, status.Code(bad.err), tc.status)
		require.Equal(t, 1, strings.Count(bad.err.Error(), "subuser s1"), bad.err.Error())
		require.Equal(t, bad.token, retried.token, "the retry uses the failed page's token")
		require.Contains(t, retried.requests, read, "the retried page reads the teammate again")

		var rl *v2.RateLimitDescription
		for _, d := range status.Convert(bad.err).Details() {
			if v, ok := d.(*v2.RateLimitDescription); ok {
				rl = v
			}
		}
		if tc.rateLimit {
			require.NotNil(t, rl, "rate-limit details on the returned error")
			require.EqualValues(t, 600, rl.GetLimit())
			require.EqualValues(t, 0, rl.GetRemaining())
			require.Equal(t, reset, strconv.FormatInt(rl.GetResetAt().AsTime().Unix(), 10))
		}

		require.Equal(t, want, walkCatalog(calls), tc.status)
	}
}

// TestScopeList_RetriedPageRereadsTeammatesReadBeforeTheFailure proves that
// when one read on a page succeeds and a later one fails, the retried page
// emits the scopes of both, so none is lost.
func TestScopeList_RetriedPageRereadsTeammatesReadBeforeTheFailure(t *testing.T) {
	api := newPagedSendGrid()
	api.teammateScopes["s3/b2"] = []string{"zz.sub.b2.read"}
	api.failOnce = map[string]int{"GET /v3/teammates/b3 obo=s3": http.StatusServiceUnavailable}

	calls, err := walkScopeListWith(t, api, false, false, scopeWalkOpts{retries: 1})
	require.NoError(t, err)

	page := "GET /v3/teammates obo=s3 offset=2"
	var bad, retried scopeListCall
	for i, c := range calls {
		if c.err != nil {
			bad, retried = c, calls[i+1]
		}
	}
	require.Error(t, bad.err)
	require.Contains(t, bad.requests, page)
	require.Contains(t, bad.requests, "GET /v3/teammates/b2 obo=s3", "b2 was read before b3 failed")
	require.Equal(t, bad.token, retried.token, "the retry uses the failed page's token")
	require.Contains(t, retried.requests, "GET /v3/teammates/b3 obo=s3")
	require.Contains(t, retried.scopes, "zz.sub.b2.read", "b2 is read again (from the http cache) on the retried page")
	require.Contains(t, retried.scopes, "zz.sub.page2.read")
}

// TestScopeList_PermanentTeammateReadErrorFailsWithItsCode proves a
// non-transient error on a sub-account teammate read fails the page that
// read it with the request's code.
func TestScopeList_PermanentTeammateReadErrorFailsWithItsCode(t *testing.T) {
	for httpStatus, want := range map[int]codes.Code{
		http.StatusUnauthorized: codes.Unauthenticated,
		http.StatusBadRequest:   codes.InvalidArgument,
		http.StatusForbidden:    codes.PermissionDenied,
	} {
		api := newPagedSendGrid()
		api.failStatus = map[string]int{"GET /v3/teammates/a1 obo=s1": httpStatus}
		calls, err := walkScopeList(t, api, false, false)
		require.Error(t, err, httpStatus)
		require.Equal(t, want, status.Code(err), httpStatus)
		last := calls[len(calls)-1]
		require.Contains(t, last.requests, "GET /v3/teammates obo=s1 offset=0", "the page that read a1 fails")
		require.Contains(t, err.Error(), "teammate a1 of subuser s1")
	}
}

// TestScopeList_TeammateUnderTwoSubusersIsReadOnce proves a sub-account
// teammate listed under two subusers is read only under the first, so a
// failure under the second is never met, and that running any page twice
// returns the same scopes.
func TestScopeList_TeammateUnderTwoSubusersIsReadOnce(t *testing.T) {
	api := newPagedSendGrid()
	api.subTeammates["s2"] = []string{"a1"}
	api.failStatus = map[string]int{"GET /v3/teammates/a1 obo=s2": http.StatusServiceUnavailable}

	calls, err := walkScopeListWith(t, api, false, false, scopeWalkOpts{repeat: true})
	require.NoError(t, err)

	reads := 0
	for _, c := range calls {
		for _, r := range c.requests {
			if strings.HasPrefix(r, "GET /v3/teammates/a1 ") {
				require.Equal(t, "GET /v3/teammates/a1 obo=s1", r)
				reads++
			}
		}
	}
	require.Equal(t, 1, reads)
	require.Contains(t, walkCatalog(calls), "zz.dup.read")
}

// TestScopeList_SubuserNotSyncedMakesNoSubuserCalls proves the catalog makes
// no subuser call when subuser is excluded from the sync filter, through the
// wiring NewLambdaConnector applies, and that it does when subuser is synced.
func TestScopeList_SubuserNotSyncedMakesNoSubuserCalls(t *testing.T) {
	for _, tc := range []struct {
		types        []string
		subuserCalls bool
	}{
		{types: []string{scopeResourceType.Id, teammateResourceType.Id}},
		{types: []string{scopeResourceType.Id, teammateResourceType.Id, subuserResourceType.Id}, subuserCalls: true},
	} {
		api := newPagedSendGrid()
		srv := httptest.NewServer(api)
		t.Cleanup(srv.Close)
		ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
		cfg := &config.Sendgrid{SendgridApiKey: "test-api-key", BaseUrl: srv.URL}
		cb, _, err := NewLambdaConnector(ctx, cfg, &cli.ConnectorOpts{SyncResourceTypeIDs: tc.types})
		require.NoError(t, err)
		var sb *scopeBuilder
		for _, s := range cb.(*Connector).ResourceSyncers(ctx) {
			if b, ok := s.(*scopeBuilder); ok {
				sb = b
			}
		}
		require.NotNil(t, sb)

		calls, err := walkScopeBuilder(t, ctx, api, sb, scopeWalkOpts{})
		require.NoError(t, err, tc.types)
		subuserCalls := 0
		for _, c := range calls {
			for _, r := range c.requests {
				if strings.Contains(r, "/v3/subusers") || strings.Contains(r, "obo=") {
					subuserCalls++
				}
			}
		}
		require.Equal(t, tc.subuserCalls, subuserCalls > 0, "subuser calls with sync types %v: %d", tc.types, subuserCalls)
		require.Contains(t, callWithRequest(t, calls, "GET /v3/teammates offset=2").scopes, "zz.parent.page2.read")
	}
}
