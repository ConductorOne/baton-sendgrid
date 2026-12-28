package connector

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"
	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/conductorone/baton-sdk/pkg/types/sessions"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// scopeStateFake models a teammate's scopes in SendGrid together with the http
// cache sitting in front of the read: GetSpecificTeammate replays the first
// response it ever produced (uhttp caches GETs for an hour and never
// invalidates them on a write), while GetSpecificTeammateNoCache always
// reports live state. SetTeammateScopes replaces the entire list, as the real
// PATCH does — so a provisioning read served from cache silently drops
// whatever the previous task wrote.
type scopeStateFake struct {
	fakeSendGridClient

	live         []string
	cached       []string
	cachedFilled bool
	// cachedReads counts reads that went through the cacheable variant, which
	// no provisioning path may use.
	cachedReads int
}

func (f *scopeStateFake) GetSpecificTeammate(_ context.Context, username sgclient.Username, _ sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	f.cachedReads++
	if !f.cachedFilled {
		f.cached = slices.Clone(f.live)
		f.cachedFilled = true
	}

	return &models.TeammateScope{
		Teammate: models.Teammate{Username: string(username)},
		Scopes:   slices.Clone(f.cached),
	}, nil
}

func (f *scopeStateFake) GetSpecificTeammateNoCache(_ context.Context, username sgclient.Username, _ sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	return &models.TeammateScope{
		Teammate: models.Teammate{Username: string(username)},
		Scopes:   slices.Clone(f.live),
	}, nil
}

func (f *scopeStateFake) SetTeammateScopes(_ context.Context, _ sgclient.Username, scopes []string, _ bool, _ sgclient.OnBehalfOf) error {
	f.live = slices.Clone(scopes)
	return nil
}

func scopeEntitlementFor(t *testing.T, scope string) *v2.Entitlement {
	t.Helper()

	scopeRs, err := scopeResource(Scope(scope))
	require.NoError(t, err)

	return &v2.Entitlement{Resource: scopeRs, Slug: assignedEntitlement}
}

func teammatePrincipal(t *testing.T) *v2.Resource {
	t.Helper()

	principal, err := teammateResource(
		&models.Teammate{Username: "alice@example.com", Email: "alice@example.com"},
		nil,
		"",
	)
	require.NoError(t, err)

	return principal
}

// Two grants for the same teammate arriving back-to-back: the second must read
// the scope list the first one wrote, not a pre-write snapshot, or it hands
// SetTeammateScopes a full list that's missing the first grant.
func TestScopeBuilder_Grant_ConsecutiveGrantsDoNotOverwriteEachOther(t *testing.T) {
	ctx := context.Background()
	client := &scopeStateFake{live: []string{"alerts.read", "mail.send"}}
	principal := teammatePrincipal(t)
	sb := newScopeBuilder(client)

	_, _, err := sb.Grant(ctx, principal, scopeEntitlementFor(t, "api_keys.read"))
	require.NoError(t, err)

	_, _, err = sb.Grant(ctx, principal, scopeEntitlementFor(t, "billing.read"))
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"alerts.read", "mail.send", "api_keys.read", "billing.read"}, client.live)
	require.Zero(t, client.cachedReads, "the read feeding SetTeammateScopes must bypass the http cache")
}

// Revoke reads the same way: it removes one scope from the live list, so a
// cached read would resurrect scopes revoked by an earlier task and drop ones
// granted by it.
func TestScopeBuilder_Revoke_ReadsLiveScopes(t *testing.T) {
	ctx := context.Background()
	client := &scopeStateFake{live: []string{"alerts.read", "mail.send"}}
	principal := teammatePrincipal(t)
	sb := newScopeBuilder(client)

	_, _, err := sb.Grant(ctx, principal, scopeEntitlementFor(t, "api_keys.read"))
	require.NoError(t, err)

	_, err = sb.Revoke(ctx, &v2.Grant{
		Principal:   principal,
		Entitlement: scopeEntitlementFor(t, "mail.send"),
	})
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"alerts.read", "api_keys.read"}, client.live)
	require.Zero(t, client.cachedReads, "the read feeding SetTeammateScopes must bypass the http cache")
}

// The idempotency short-circuits decide off the same read, so they must also
// see live state: a scope granted by a previous task must be reported as
// already granted rather than re-written.
func TestScopeBuilder_Grant_AlreadyGrantedUsesLiveScopes(t *testing.T) {
	ctx := context.Background()
	client := &scopeStateFake{live: []string{"alerts.read"}}
	principal := teammatePrincipal(t)
	sb := newScopeBuilder(client)

	_, _, err := sb.Grant(ctx, principal, scopeEntitlementFor(t, "api_keys.read"))
	require.NoError(t, err)

	grants, annos, err := sb.Grant(ctx, principal, scopeEntitlementFor(t, "api_keys.read"))
	require.NoError(t, err)
	require.Empty(t, grants)
	require.True(t, annos.Contains(&v2.GrantAlreadyExists{}))
	require.ElementsMatch(t, []string{"alerts.read", "api_keys.read"}, client.live)
	require.Zero(t, client.cachedReads, "the read feeding SetTeammateScopes must bypass the http cache")
}

// TestScopeBuilder_List_UnionFloorAndLive proves the catalog is the sorted,
// duplicate-free union of the static floor and the GET /v3/scopes response.
func TestScopeBuilder_List_UnionFloorAndLive(t *testing.T) {
	client := &scopeStateFake{fakeSendGridClient: fakeSendGridClient{
		scopes: []string{"mail.send", "sso.settings.read", "alerts.read"}, // alerts.read is in the floor too
	}}

	sb := newScopeBuilder(client)
	rv, results, err := sb.List(context.Background(), nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.NotNil(t, results)

	var got []string
	for _, r := range rv {
		require.Equal(t, scopeResourceType.Id, r.Id.ResourceType)
		require.Equal(t, string(Scope(r.Id.Resource)), r.Id.Resource, "scope resource ID must be the vendor scope string")
		got = append(got, r.Id.Resource)
	}

	require.Contains(t, got, "billing.create", "floor-only scope must survive the union")
	require.Contains(t, got, "sso.settings.read", "live-only scope must be added")
	require.Contains(t, got, "mail.send")

	require.True(t, slices.IsSorted(got), "catalog must be emitted sorted by scope string")

	seen := make(map[string]struct{})
	for _, s := range got {
		_, dup := seen[s]
		require.False(t, dup, "duplicate scope resource %s in catalog", s)
		seen[s] = struct{}{}
	}

	// The union is a superset of the floor.
	for scope := range SendGridScopes {
		require.Contains(t, seen, string(scope), "floor scope %s must still be listed", scope)
	}
}

// TestScopeBuilder_List_ExcludesNonGrantFlagsFromLiveCatalog proves the
// account/UI state flags GET /v3/scopes returns never become scope resources,
// so they are never offered as assignable entitlements.
func TestScopeBuilder_List_ExcludesNonGrantFlagsFromLiveCatalog(t *testing.T) {
	flags := []string{
		"2fa_exempt",
		"2fa_required",
		"sender_verification_eligible",
		"sender_verification_legacy",
		"signup.trigger_confirmation",
		"ui.confirm_email",
		"ui.provision",
		"ui.signup_complete",
	}
	client := &scopeStateFake{fakeSendGridClient: fakeSendGridClient{
		scopes: append([]string{"mail.send", "sso.settings.read"}, flags...),
	}}

	sb := newScopeBuilder(client)
	rv, _, err := sb.List(context.Background(), nil, rs.SyncOpAttrs{})
	require.NoError(t, err)

	got := make(map[string]struct{}, len(rv))
	for _, r := range rv {
		got[r.Id.Resource] = struct{}{}
	}
	require.Contains(t, got, "sso.settings.read", "live-only grantable scope must still be added")
	for _, flag := range flags {
		require.NotContains(t, got, flag, "non-grantable flag %s must not become a scope resource", flag)
	}
}

// TestScopeBuilder_List_LiveScopesErrorFailsList proves a failed
// GET /v3/scopes fails the List with the request's gRPC code after one call,
// with no Warn line: the syncer retries Unavailable and DeadlineExceeded and
// surfaces the others, and no smaller catalog is emitted.
func TestScopeBuilder_List_LiveScopesErrorFailsList(t *testing.T) {
	for _, code := range []codes.Code{
		codes.Unauthenticated,
		codes.PermissionDenied,
		codes.NotFound,
		codes.Unavailable,
		codes.DeadlineExceeded,
	} {
		client := newCatalogFake()
		client.scopesErr = status.Error(code, "scopes request failed")
		logs := &logCapture{LevelEnabler: zapcore.DebugLevel}
		ctx := ctxzap.ToContext(context.Background(), zap.New(logs))

		rv, _, err := newScopeBuilder(client).List(ctx, nil, rs.SyncOpAttrs{})

		require.Error(t, err, code.String())
		require.Equal(t, code, status.Code(err), code.String())
		require.Empty(t, rv, code.String())
		require.Equal(t, 1, client.scopesCalls, code.String())
		require.Empty(t, logsAtLevel(logs, zapcore.WarnLevel), code.String())
	}
}

// TestScopeBuilder_List_LiveScopesEmptyUsesStatic proves an empty
// GET /v3/scopes response is a valid catalog: the List succeeds with the
// static floor.
func TestScopeBuilder_List_LiveScopesEmptyUsesStatic(t *testing.T) {
	client := newCatalogFake()
	client.scopes = []string{}

	rv, results, err := newScopeBuilder(client).List(context.Background(), nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.Empty(t, results.NextPageToken)
	require.Len(t, rv, len(SendGridScopes))
	for _, r := range rv {
		require.Contains(t, SendGridScopes, Scope(r.Id.Resource))
	}
	require.Equal(t, 1, client.scopesCalls)
	require.Empty(t, client.detailCalls)
}

func logsAtLevel(logs *logCapture, level zapcore.Level) []logEntry {
	var rv []logEntry
	for _, e := range logs.entries {
		if e.level == level {
			rv = append(rv, e)
		}
	}
	return rv
}

// catalogFake reports per-teammate scopes, keyed by on-behalf-of and username,
// so tests can model parent and sub-account teammates holding different
// scopes.
type catalogFake struct {
	fakeSendGridClient

	// teammateScopesBy maps catalogKey(onBehalfOf, username) to the scopes
	// GetSpecificTeammate reports; a missing key is a 404.
	teammateScopesBy map[string][]string

	detailCalls []string
	scopesCalls int
}

func catalogKey(onBehalfOf sgclient.OnBehalfOf, username string) string {
	return string(onBehalfOf) + "/" + username
}

func (f *catalogFake) GetScopes(ctx context.Context) ([]string, error) {
	f.scopesCalls++
	return f.fakeSendGridClient.GetScopes(ctx)
}

func (f *catalogFake) GetSpecificTeammate(_ context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	f.detailCalls = append(f.detailCalls, catalogKey(onBehalfOf, string(username)))
	scopes, ok := f.teammateScopesBy[catalogKey(onBehalfOf, string(username))]
	if !ok {
		return nil, status.Error(codes.NotFound, "teammate does not exist")
	}
	return &models.TeammateScope{
		Teammate: models.Teammate{Username: string(username)},
		Scopes:   scopes,
	}, nil
}

// newCatalogFake models a parent admin and a sub-account-only teammate, each
// holding a scope absent from both the static floor and GET /v3/scopes. The
// parent admin is also listed under the subuser, as SendGrid does for global
// admins.
func newCatalogFake() *catalogFake {
	admin := &models.Teammate{Username: "admin-1", Email: "admin-1@example.com", IsAdmin: true}
	local := &models.Teammate{Username: "local-1", Email: "local-1@example.com"}
	return &catalogFake{
		fakeSendGridClient: fakeSendGridClient{
			globalTeammates: []*models.Teammate{admin},
			subusers:        []models.Subuser{{Id: 1, Username: "sub1", Email: "sub1@example.com"}},
			subuserTeammates: map[string][]*models.Teammate{
				"sub1": {admin, local},
			},
			scopes: []string{"mail.send", "zz.live.only.read"},
		},
		teammateScopesBy: map[string][]string{
			catalogKey("", "admin-1"):     {"billing.read", "mail.send", "zz.offcatalog.parent.read", "2fa_exempt", "ui.provision"},
			catalogKey("sub1", "admin-1"): {"billing.read", "mail.send", "zz.offcatalog.parent.read"},
			catalogKey("sub1", "local-1"): {"mail.send", "zz.offcatalog.sub.read", "sender_verification_legacy"},
		},
	}
}

// subuserAccessForbiddenFake answers subuser_access like SendGrid does for a
// teammate that only exists inside a subuser: 403 when read with
// on-behalf-of. Parent-scope reads succeed with no subuser access.
type subuserAccessForbiddenFake struct {
	*catalogFake
}

func (f *subuserAccessForbiddenFake) GetTeammatesSubAccess(_ context.Context, _ sgclient.Username, _ *pagination.Token, onBehalfOf sgclient.OnBehalfOf) ([]*models.TeammateSubuser, string, error) {
	if onBehalfOf != "" {
		return nil, "", status.Error(codes.PermissionDenied, "403 Forbidden")
	}
	return nil, "", nil
}

// TestScopeGrants_SubaccountScopesOutsideBothCatalogsResolve runs the scope
// List, the teammate List (parent and subuser), the scope List under each
// teammate and Grants as the syncer does,
// with the expected subuser_access 403, and proves every scope grant resolves
// to an "assigned" entitlement, including scopes absent from the floor and
// GET /v3/scopes, which only the scope List under each teammate returns.
func TestScopeGrants_SubaccountScopesOutsideBothCatalogsResolve(t *testing.T) {
	ctx := context.Background()
	client := &subuserAccessForbiddenFake{catalogFake: newCatalogFake()}

	sb := newScopeBuilder(client)
	listed, _, err := sb.List(ctx, nil, rs.SyncOpAttrs{})
	require.NoError(t, err)

	session := newFakeSessionStore()
	tb := newTeammateBuilder(client, false)
	sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)
	listed = append(listed, drainTeammateList(t, tb, nil, session)...)
	listed = append(listed, drainTeammateList(t, tb, sub1ResourceID, session)...)
	for _, r := range slices.Clone(listed) {
		if r.Id.ResourceType != teammateResourceType.Id {
			continue
		}
		children, _, err := sb.List(ctx, r.Id, rs.SyncOpAttrs{Session: session})
		require.NoError(t, err)
		listed = append(listed, children...)
	}

	// Entitlement IDs as the syncer stores them: scopeBuilder.Entitlements for
	// every stored scope resource, whichever List returned it.
	var teammates []*v2.Resource
	entitlementIDs := make(map[string]struct{})
	for _, r := range listed {
		if r.Id.ResourceType == teammateResourceType.Id {
			teammates = append(teammates, r)
			continue
		}
		ents, _, err := sb.Entitlements(ctx, r, rs.SyncOpAttrs{})
		require.NoError(t, err)
		for _, e := range ents {
			entitlementIDs[e.GetId()] = struct{}{}
		}
	}
	require.Len(t, teammates, 2, "parent admin once, sub-account teammate once")

	granted := make(map[string][]string)
	for _, tm := range teammates {
		grants, results, err := tb.Grants(ctx, tm, rs.SyncOpAttrs{PageToken: pagination.Token{}})
		require.NoError(t, err, "the subuser_access 403 for %s must be tolerated", tm.Id.Resource)
		require.Empty(t, results.NextPageToken)
		for _, g := range grants {
			res := g.GetEntitlement().GetResource()
			if res.GetId().GetResourceType() != scopeResourceType.Id {
				continue
			}
			require.Contains(t, entitlementIDs, g.GetEntitlement().GetId(), "scope grant references an entitlement that is never created")
			granted[tm.Id.Resource] = append(granted[tm.Id.Resource], res.GetId().GetResource())
		}
	}

	require.ElementsMatch(t, []string{"billing.read", "mail.send", "zz.offcatalog.parent.read"}, granted["admin-1"])
	require.ElementsMatch(t, []string{"mail.send", "zz.offcatalog.sub.read"}, granted["local-1"])
}

// childScopeIDs returns the IDs of the scope resources a child List returned.
func childScopeIDs(t *testing.T, rv []*v2.Resource) []string {
	t.Helper()
	ids := []string{}
	for _, r := range rv {
		require.Equal(t, scopeResourceType.Id, r.Id.ResourceType)
		require.Nil(t, r.ParentResourceId, "a scope held by several teammates is stored once, with no parent")
		ids = append(ids, r.Id.Resource)
	}
	return ids
}

func teammateID(t *testing.T, username string) *v2.ResourceId {
	t.Helper()
	id, err := rs.NewResourceID(teammateResourceType, username)
	require.NoError(t, err)
	return id
}

// TestScopeBuilder_List_UnexpectedParentIsIgnored proves a parent other than
// a teammate returns nothing and makes no request.
func TestScopeBuilder_List_UnexpectedParentIsIgnored(t *testing.T) {
	client := newCatalogFake()
	sub1, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)

	rv, results, err := newScopeBuilder(client).List(context.Background(), sub1, rs.SyncOpAttrs{Session: newFakeSessionStore()})
	require.NoError(t, err)
	require.Nil(t, results)
	require.Empty(t, rv)
	require.Empty(t, client.detailCalls)
	require.Zero(t, client.scopesCalls)
}

// TestScopeBuilder_List_TeammateScopesUnderItsCoverage proves the scope List
// under a teammate reads it on the on-behalf-of its coverage names: parent
// scope for "parent" coverage, for no coverage and with no session, and the
// recorded subuser otherwise, resolved from the session or from the subuser
// listing. It returns the teammate's grantable scopes outside the floor, sorted
// and once each.
func TestScopeBuilder_List_TeammateScopesUnderItsCoverage(t *testing.T) {
	for _, c := range []struct {
		name     string
		username string
		session  map[string]string
		read     string
		want     []string
	}{
		{"parent coverage", "admin-1", map[string]string{teammateCoveredSessionKeyPrefix + "admin-1": teammateCoveredAtParent}, catalogKey("", "admin-1"), []string{"zz.offcatalog.parent.read"}},
		{"no coverage", "admin-1", map[string]string{}, catalogKey("", "admin-1"), []string{"zz.offcatalog.parent.read"}},
		{"no session", "admin-1", nil, catalogKey("", "admin-1"), []string{"zz.offcatalog.parent.read"}},
		{"subuser coverage", "local-1", map[string]string{
			teammateCoveredSessionKeyPrefix + "local-1": "1",
			subuserUsernameSessionKeyPrefix + "1":       "sub1",
		}, catalogKey("sub1", "local-1"), []string{"zz.offcatalog.sub.read"}},
		{"subuser coverage, username not in the session", "local-1", map[string]string{
			teammateCoveredSessionKeyPrefix + "local-1": "1",
		}, catalogKey("sub1", "local-1"), []string{"zz.offcatalog.sub.read"}},
	} {
		client := newCatalogFake()
		client.teammateScopesBy[catalogKey("", "admin-1")] = []string{"zz.offcatalog.parent.read", "mail.send", "zz.offcatalog.parent.read", "2fa_exempt", "ui.provision"}
		opts := rs.SyncOpAttrs{}
		if c.session != nil {
			session := newFakeSessionStore()
			for k, v := range c.session {
				session.data[k] = []byte(v)
			}
			opts.Session = session
		}

		rv, results, err := newScopeBuilder(client).List(context.Background(), teammateID(t, c.username), opts)
		require.NoError(t, err, c.name)
		require.Empty(t, results.NextPageToken, c.name)
		require.Equal(t, c.want, childScopeIDs(t, rv), c.name)
		require.Equal(t, []string{c.read}, client.detailCalls, c.name)
		require.Zero(t, client.scopesCalls, c.name)
	}
}

// TestScopeBuilder_List_TeammateScopesFlagsAndFloorFiltered proves the scope
// List under a teammate returns no static floor scope and no non-grantable
// flag, so it adds only the scopes the root List cannot know.
func TestScopeBuilder_List_TeammateScopesFlagsAndFloorFiltered(t *testing.T) {
	client := newCatalogFake()
	client.teammateScopesBy[catalogKey("", "admin-1")] = []string{
		"billing.read", "mail.send", "zz.b.read", "zz.a.read",
		"2fa_exempt", "2fa_required", "sender_verification_eligible", "sender_verification_legacy", "signup.trigger_confirmation", "ui.provision",
	}

	rv, _, err := newScopeBuilder(client).List(context.Background(), teammateID(t, "admin-1"), rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.Equal(t, []string{"zz.a.read", "zz.b.read"}, childScopeIDs(t, rv))
}

// failingSessionStore fails every read.
type failingSessionStore struct {
	*fakeSessionStore
}

func (f failingSessionStore) Get(_ context.Context, _ string, _ ...sessions.SessionStoreOption) ([]byte, bool, error) {
	return nil, false, status.Error(codes.Unavailable, "session read failed")
}

// TestScopeBuilder_List_TeammateCoverageReadErrorFailsList proves a failed
// coverage read fails the List with its code instead of reading the teammate
// under a guessed on-behalf-of.
func TestScopeBuilder_List_TeammateCoverageReadErrorFailsList(t *testing.T) {
	client := newCatalogFake()
	rv, _, err := newScopeBuilder(client).List(context.Background(), teammateID(t, "local-1"), rs.SyncOpAttrs{Session: failingSessionStore{newFakeSessionStore()}})
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Empty(t, rv)
	require.Empty(t, client.detailCalls)
}

// TestScopeBuilder_List_TeammateReadErrors proves, through the real client,
// that a 404 on the teammate read returns no scopes, and any other status,
// 403 included, fails the List with its gRPC code, the rate-limit details of a
// 429 and one connector prefix.
func TestScopeBuilder_List_TeammateReadErrors(t *testing.T) {
	for _, c := range []struct {
		status int
		code   codes.Code
	}{
		{http.StatusNotFound, codes.OK},
		{http.StatusUnauthorized, codes.Unauthenticated},
		{http.StatusForbidden, codes.PermissionDenied},
		{http.StatusTooManyRequests, codes.Unavailable},
		{http.StatusServiceUnavailable, codes.Unavailable},
	} {
		name := http.StatusText(c.status)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "/v3/teammates/admin-1", r.URL.Path, name)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-RateLimit-Limit", "10")
			w.Header().Set("X-RateLimit-Remaining", "0")
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
			w.WriteHeader(c.status)
			_, _ = w.Write([]byte(`{"errors":[{"field":null,"message":"failed"}]}`))
		}))
		ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
		client, err := sgclient.NewClient(ctx, srv.URL, "test-api-key")
		require.NoError(t, err)

		rv, _, err := newScopeBuilder(client).List(ctx, teammateID(t, "admin-1"), rs.SyncOpAttrs{Session: newFakeSessionStore()})
		srv.Close()
		require.Empty(t, rv, name)
		if c.code == codes.OK {
			require.NoError(t, err, name)
			continue
		}
		require.Equal(t, c.code, status.Code(err), name)
		require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
		require.Contains(t, err.Error(), "teammate admin-1", name)
		if c.status == http.StatusTooManyRequests {
			st, _ := status.FromError(err)
			var limited bool
			for _, d := range st.Details() {
				if rl, ok := d.(*v2.RateLimitDescription); ok {
					limited = rl.GetStatus() == v2.RateLimitDescription_STATUS_OVERLIMIT
				}
			}
			require.True(t, limited, "the 429's rate-limit description survives the wrap")
		}
	}
}

// droppingScopeFake keeps each teammate's scopes and admin status per
// on-behalf-of, as SendGrid does. SetTeammateScopes always succeeds. It drops
// the scopes in ignored, as SendGrid was seen to do with scopes it does not
// assign to non-admins. Keeping the scopes in kept and, with adminKeepsScopes,
// every scope of an admin simulates a possible answer, not one seen.
type droppingScopeFake struct {
	fakeSendGridClient

	// scopesBy maps catalogKey(onBehalfOf, username) to the teammate's scopes;
	// a missing key is a 404.
	scopesBy         map[string][]string
	admins           map[string]bool
	ignored          map[string]struct{}
	kept             map[string]struct{}
	adminKeepsScopes bool
	// readErrAfterWrite fails every read that follows a write.
	readErrAfterWrite error

	reads        []string
	writes       []string
	writeIsAdmin []bool
	// cachedReads counts reads through the HTTP cache, which serves the
	// scopes as they were before the first write.
	cachedReads int
	preWrite    map[string][]string
}

func (f *droppingScopeFake) GetSpecificTeammateNoCache(_ context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	key := catalogKey(onBehalfOf, string(username))
	f.reads = append(f.reads, key)
	if len(f.writes) > 0 && f.readErrAfterWrite != nil {
		return nil, f.readErrAfterWrite
	}
	return f.teammate(f.scopesBy, key, username)
}

func (f *droppingScopeFake) GetSpecificTeammate(_ context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	f.cachedReads++
	if f.preWrite != nil {
		return f.teammate(f.preWrite, catalogKey(onBehalfOf, string(username)), username)
	}
	return f.teammate(f.scopesBy, catalogKey(onBehalfOf, string(username)), username)
}

func (f *droppingScopeFake) teammate(scopesBy map[string][]string, key string, username sgclient.Username) (*models.TeammateScope, error) {
	scopes, ok := scopesBy[key]
	if !ok {
		return nil, status.Error(codes.NotFound, "teammate does not exist")
	}
	return &models.TeammateScope{
		Teammate: models.Teammate{Username: string(username), IsAdmin: f.admins[key]},
		Scopes:   slices.Clone(scopes),
	}, nil
}

func (f *droppingScopeFake) SetTeammateScopes(_ context.Context, username sgclient.Username, scopes []string, isAdmin bool, onBehalfOf sgclient.OnBehalfOf) error {
	key := catalogKey(onBehalfOf, string(username))
	f.writes = append(f.writes, key)
	f.writeIsAdmin = append(f.writeIsAdmin, isAdmin)
	if f.preWrite == nil {
		f.preWrite = maps.Clone(f.scopesBy)
	}

	stored := slices.DeleteFunc(slices.Clone(scopes), func(s string) bool {
		_, drop := f.ignored[s]
		return drop
	})
	for _, s := range f.scopesBy[key] {
		_, keep := f.kept[s]
		if (keep || (f.admins[key] && f.adminKeepsScopes)) && !slices.Contains(stored, s) {
			stored = append(stored, s)
		}
	}
	f.scopesBy[key] = stored
	f.admins[key] = isAdmin
	return nil
}

func newDroppingScopeFake(ignored ...string) *droppingScopeFake {
	f := &droppingScopeFake{
		scopesBy: map[string][]string{
			catalogKey("", "alice@example.com"): {"mail.send", "user.profile.read"},
		},
		admins:  make(map[string]bool),
		ignored: make(map[string]struct{}),
		kept:    make(map[string]struct{}),
	}
	for _, s := range ignored {
		f.ignored[s] = struct{}{}
	}
	return f
}

// A scope SendGrid drops from the PATCH while answering 2xx fails the Grant
// with FailedPrecondition, names the scope and the teammate, and returns no
// grant.
func TestScopeBuilder_Grant_IgnoredScopeFailsPrecondition(t *testing.T) {
	client := newDroppingScopeFake("teammates.read")

	grants, annos, err := newScopeBuilder(client).Grant(context.Background(), teammatePrincipal(t), scopeEntitlementFor(t, "teammates.read"))

	require.Equal(t, codes.FailedPrecondition, status.Code(err), err)
	require.Contains(t, err.Error(), "SendGrid accepted the request but did not assign scope teammates.read to teammate alice@example.com")
	require.NotContains(t, err.Error(), "admin")
	require.NotContains(t, err.Error(), "\n")
	require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
	require.Nil(t, grants)
	require.Nil(t, annos)
	require.Len(t, client.writes, 1)
	require.Len(t, client.reads, 2, "one read before the write and one after it")
	require.ElementsMatch(t, []string{"mail.send", "user.profile.read"}, client.scopesBy[catalogKey("", "alice@example.com")])
}

// A scope the read after the write shows returns the grant for the requested
// entitlement.
func TestScopeBuilder_Grant_AppliedScopeReturnsGrant(t *testing.T) {
	client := newDroppingScopeFake("teammates.read")
	principal := teammatePrincipal(t)
	entitlement := scopeEntitlementFor(t, "sso.settings.read")

	grants, annos, err := newScopeBuilder(client).Grant(context.Background(), principal, entitlement)

	require.NoError(t, err)
	require.Empty(t, annos)
	require.Len(t, grants, 1)
	require.Equal(t, "sso.settings.read", grants[0].GetEntitlement().GetResource().GetId().GetResource())
	require.Equal(t, principal.GetId().GetResource(), grants[0].GetPrincipal().GetId().GetResource())
	require.Equal(t, entitlement.GetResource().GetId().GetResource(), grants[0].GetEntitlement().GetResource().GetId().GetResource())
	require.Len(t, client.writes, 1)
	require.Len(t, client.reads, 2, "one read before the write and one after it")
	require.ElementsMatch(t, []string{"mail.send", "user.profile.read", "sso.settings.read"}, client.scopesBy[catalogKey("", "alice@example.com")])
}

// A failed read after the write fails the Grant with that read's code and one
// connector prefix, and returns no grant. The scope was written, so a retry
// finds it held and reports GrantAlreadyExists.
func TestScopeBuilder_Grant_ReadAfterWriteErrorKeepsCode(t *testing.T) {
	for _, code := range []codes.Code{
		codes.Unavailable,
		codes.DeadlineExceeded,
		codes.PermissionDenied,
		codes.NotFound,
	} {
		client := newDroppingScopeFake()
		client.readErrAfterWrite = status.Error(code, "read failed")
		principal := teammatePrincipal(t)
		sb := newScopeBuilder(client)

		grants, _, err := sb.Grant(context.Background(), principal, scopeEntitlementFor(t, "mail.batch.read"))
		require.Equal(t, code, status.Code(err), code.String())
		require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
		require.Contains(t, err.Error(), "teammate alice@example.com", code.String())
		require.Nil(t, grants, code.String())

		client.readErrAfterWrite = nil
		grants, annos, err := sb.Grant(context.Background(), principal, scopeEntitlementFor(t, "mail.batch.read"))
		require.NoError(t, err, code.String())
		require.Empty(t, grants, code.String())
		require.True(t, annos.Contains(&v2.GrantAlreadyExists{}), code.String())
		require.Len(t, client.writes, 1, code.String())
	}
}

// A scope the teammate already holds is reported as GrantAlreadyExists from the
// first read, with no write and no read after it.
func TestScopeBuilder_Grant_AlreadyHeldNoWriteNoExtraRead(t *testing.T) {
	client := newDroppingScopeFake()

	grants, annos, err := newScopeBuilder(client).Grant(context.Background(), teammatePrincipal(t), scopeEntitlementFor(t, "mail.send"))

	require.NoError(t, err)
	require.Empty(t, grants)
	require.True(t, annos.Contains(&v2.GrantAlreadyExists{}))
	require.Empty(t, client.writes)
	require.Len(t, client.reads, 1)
}

// A sub-account teammate is written and read back under the on-behalf-of that
// found it, including when the subuser username stored at sync time is stale
// and the current one is resolved from the subuser ID.
func TestScopeBuilder_Grant_SubaccountTeammateReadBackOnSameOnBehalfOf(t *testing.T) {
	for _, c := range []struct {
		name          string
		storedSubuser string
		wantReads     []string
	}{
		{"current subuser username", "sub1", []string{catalogKey("sub1", "local-1"), catalogKey("sub1", "local-1")}},
		{"stale subuser username", "sub1-renamed-since", []string{catalogKey("sub1-renamed-since", "local-1"), catalogKey("sub1", "local-1"), catalogKey("sub1", "local-1")}},
	} {
		for _, ignored := range []bool{false, true} {
			client := newDroppingScopeFake()
			client.subusers = []models.Subuser{{Id: 1, Username: "sub1", Email: "sub1@example.com"}}
			client.scopesBy[catalogKey("sub1", "local-1")] = []string{"user.profile.read"}
			if ignored {
				client.ignored["teammates.read"] = struct{}{}
			}
			sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
			require.NoError(t, err)
			principal, err := teammateResource(&models.Teammate{Username: "local-1", Email: "local-1@example.com"}, sub1ResourceID, c.storedSubuser)
			require.NoError(t, err)
			scope := "mail.send"
			if ignored {
				scope = "teammates.read"
			}

			grants, _, err := newScopeBuilder(client).Grant(context.Background(), principal, scopeEntitlementFor(t, scope))

			if ignored {
				require.Equal(t, codes.FailedPrecondition, status.Code(err), c.name)
				require.Nil(t, grants, c.name)
			} else {
				require.NoError(t, err, c.name)
				require.Len(t, grants, 1, c.name)
			}
			require.Equal(t, []string{catalogKey("sub1", "local-1")}, client.writes, c.name)
			require.Equal(t, c.wantReads, client.reads, c.name)
			require.Equal(t, []string{"mail.send", "user.profile.read"}, client.scopesBy[catalogKey("", "alice@example.com")], "the parent teammate is untouched")
		}
	}
}

// A grant on an admin writes is_admin true, so adding a scope never demotes
// the teammate.
func TestScopeBuilder_Grant_AdminTeammateKeepsAdminStatus(t *testing.T) {
	client := newDroppingScopeFake()
	key := catalogKey("", "alice@example.com")
	client.admins[key] = true
	client.adminKeepsScopes = true

	grants, _, err := newScopeBuilder(client).Grant(context.Background(), teammatePrincipal(t), scopeEntitlementFor(t, "sso.settings.read"))

	require.NoError(t, err)
	require.Len(t, grants, 1)
	require.Equal(t, []bool{true}, client.writeIsAdmin)
	require.True(t, client.admins[key])
	require.ElementsMatch(t, []string{"mail.send", "user.profile.read", "sso.settings.read"}, client.scopesBy[key])
	require.Zero(t, client.cachedReads)
}

// A revoke on an admin writes is_admin true. When SendGrid keeps the admin's
// scope, Revoke fails with FailedPrecondition and says that admin status must
// be removed first; when SendGrid removes it, Revoke succeeds.
func TestScopeBuilder_Revoke_AdminTeammate(t *testing.T) {
	for _, keeps := range []bool{true, false} {
		client := newDroppingScopeFake()
		key := catalogKey("", "alice@example.com")
		client.admins[key] = true
		client.adminKeepsScopes = keeps

		annos, err := newScopeBuilder(client).Revoke(context.Background(), &v2.Grant{
			Principal:   teammatePrincipal(t),
			Entitlement: scopeEntitlementFor(t, "mail.send"),
		})

		require.Equal(t, []bool{true}, client.writeIsAdmin)
		require.True(t, client.admins[key])
		require.Len(t, client.writes, 1)
		require.Len(t, client.reads, 2, "one read before the write and one after it")
		require.Zero(t, client.cachedReads)
		require.Nil(t, annos)
		if keeps {
			require.Equal(t, codes.FailedPrecondition, status.Code(err), err)
			require.Contains(t, err.Error(), "did not remove scope mail.send from teammate alice@example.com")
			require.Contains(t, err.Error(), "admins hold every scope, so remove the teammate's admin status first")
			require.NotContains(t, err.Error(), "\n")
			require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
			require.ElementsMatch(t, []string{"mail.send", "user.profile.read"}, client.scopesBy[key])
		} else {
			require.NoError(t, err)
			require.Equal(t, []string{"user.profile.read"}, client.scopesBy[key])
		}
	}
}

// SendGrid answers 400 to a scope removal on an admin. Revoke keeps the code
// and SendGrid's message and says that admin status must be removed first. The
// same 400 on a non-admin, or another code on an admin, gets no hint.
func TestScopeBuilder_Revoke_RejectedWrite(t *testing.T) {
	for _, c := range []struct {
		isAdmin    bool
		httpStatus int
		code       codes.Code
		wantHint   bool
	}{
		{true, http.StatusBadRequest, codes.InvalidArgument, true},
		{false, http.StatusBadRequest, codes.InvalidArgument, false},
		{true, http.StatusForbidden, codes.PermissionDenied, false},
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPatch {
				w.WriteHeader(c.httpStatus)
				_, _ = w.Write([]byte(`{"errors":[{"field":"scopes","message":"rejected by vendor"}]}`))
				return
			}
			_, _ = fmt.Fprintf(w, `{"username":"alice@example.com","is_admin":%t,"scopes":["mail.send"]}`, c.isAdmin)
		}))
		ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
		client, err := sgclient.NewClient(ctx, srv.URL, "test-api-key")
		require.NoError(t, err)

		_, err = newScopeBuilder(client).Revoke(ctx, &v2.Grant{
			Principal:   teammatePrincipal(t),
			Entitlement: scopeEntitlementFor(t, "mail.send"),
		})
		srv.Close()

		require.Equal(t, c.code, status.Code(err), err)
		require.Contains(t, err.Error(), "rejected by vendor")
		if c.wantHint {
			require.Contains(t, err.Error(), "removing scope mail.send from teammate alice@example.com")
			require.Contains(t, err.Error(), "remove the teammate's admin status first")
		} else {
			require.NotContains(t, err.Error(), "admin status")
		}
	}
}

// A scope SendGrid keeps on a non-admin after a 2xx fails the Revoke with
// FailedPrecondition, naming the scope and the teammate without an admin hint.
func TestScopeBuilder_Revoke_IgnoredForNonAdminFailsPrecondition(t *testing.T) {
	client := newDroppingScopeFake()
	client.kept["mail.send"] = struct{}{}

	annos, err := newScopeBuilder(client).Revoke(context.Background(), &v2.Grant{
		Principal:   teammatePrincipal(t),
		Entitlement: scopeEntitlementFor(t, "mail.send"),
	})

	require.Equal(t, codes.FailedPrecondition, status.Code(err), err)
	require.Contains(t, err.Error(), "SendGrid accepted the request but did not remove scope mail.send from teammate alice@example.com")
	require.NotContains(t, err.Error(), "admin")
	require.NotContains(t, err.Error(), "\n")
	require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
	require.Nil(t, annos)
	require.Equal(t, []bool{false}, client.writeIsAdmin)
	require.Len(t, client.reads, 2, "one read before the write and one after it")
}

// A scope absent from the read after the write is revoked, with no
// annotations.
func TestScopeBuilder_Revoke_AppliedReturnsNoError(t *testing.T) {
	client := newDroppingScopeFake()

	annos, err := newScopeBuilder(client).Revoke(context.Background(), &v2.Grant{
		Principal:   teammatePrincipal(t),
		Entitlement: scopeEntitlementFor(t, "mail.send"),
	})

	require.NoError(t, err)
	require.Nil(t, annos)
	require.Equal(t, []string{"user.profile.read"}, client.scopesBy[catalogKey("", "alice@example.com")])
	require.Len(t, client.writes, 1)
	require.Len(t, client.reads, 2, "one read before the write and one after it")
	require.Zero(t, client.cachedReads)
}

// A teammate that is gone when read after the write holds no scope, so the
// Revoke succeeds.
func TestScopeBuilder_Revoke_TeammateGoneAfterWriteSucceeds(t *testing.T) {
	client := newDroppingScopeFake()
	client.readErrAfterWrite = status.Error(codes.NotFound, "teammate does not exist")

	annos, err := newScopeBuilder(client).Revoke(context.Background(), &v2.Grant{
		Principal:   teammatePrincipal(t),
		Entitlement: scopeEntitlementFor(t, "mail.send"),
	})

	require.NoError(t, err)
	require.Nil(t, annos)
	require.Len(t, client.writes, 1)
}

// Any other failed read after the write fails the Revoke with that read's code
// and one connector prefix. The scope was removed, so a retry finds it absent
// and reports GrantAlreadyRevoked without a second write.
func TestScopeBuilder_Revoke_ReadAfterWriteErrorKeepsCode(t *testing.T) {
	for _, code := range []codes.Code{
		codes.Unavailable,
		codes.DeadlineExceeded,
		codes.PermissionDenied,
		codes.Unauthenticated,
	} {
		client := newDroppingScopeFake()
		client.readErrAfterWrite = status.Error(code, "read failed")
		sb := newScopeBuilder(client)
		g := &v2.Grant{Principal: teammatePrincipal(t), Entitlement: scopeEntitlementFor(t, "mail.send")}

		_, err := sb.Revoke(context.Background(), g)
		require.Equal(t, code, status.Code(err), code.String())
		require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
		require.Contains(t, err.Error(), "teammate alice@example.com after revoking mail.send", code.String())

		client.readErrAfterWrite = nil
		annos, err := sb.Revoke(context.Background(), g)
		require.NoError(t, err, code.String())
		require.True(t, annos.Contains(&v2.GrantAlreadyRevoked{}), code.String())
		require.Len(t, client.writes, 1, code.String())
	}
}

// TestScopeBuilder_Entitlements_TeammatesScopesAreNotGrantable proves a
// teammates.* scope is offered without a grantable principal type, while every
// other scope keeps it, and that the entitlement is otherwise unchanged.
func TestScopeBuilder_Entitlements_TeammatesScopesAreNotGrantable(t *testing.T) {
	for _, c := range []struct {
		scope        string
		wantGrantees []string
	}{
		{"teammates.read", nil},
		{"teammates.create", nil},
		{"mail.send", []string{teammateResourceType.Id}},
		{"teammates_other.read", []string{teammateResourceType.Id}},
	} {
		scopeRs, err := scopeResource(Scope(c.scope))
		require.NoError(t, err)

		ents, _, err := newScopeBuilder(nil).Entitlements(context.Background(), scopeRs, rs.SyncOpAttrs{})
		require.NoError(t, err)
		require.Len(t, ents, 1, c.scope)

		var grantees []string
		for _, rt := range ents[0].GetGrantableTo() {
			grantees = append(grantees, rt.GetId())
		}
		require.Equal(t, c.wantGrantees, grantees, c.scope)
		require.Equal(t, "scope:"+c.scope+":"+assignedEntitlement, ents[0].GetId(), c.scope)
		require.Equal(t, teammateResourceType.DisplayName+" scope "+scopeRs.DisplayName, ents[0].GetDisplayName(), c.scope)
	}
}

// A sub-account teammate is written and read back under the on-behalf-of that
// found it, including when the stored subuser username is stale.
func TestScopeBuilder_Revoke_SubaccountTeammateReadBackOnSameOnBehalfOf(t *testing.T) {
	for _, c := range []struct {
		name          string
		storedSubuser string
		wantReads     []string
	}{
		{"current subuser username", "sub1", []string{catalogKey("sub1", "local-1"), catalogKey("sub1", "local-1")}},
		{"stale subuser username", "sub1-renamed-since", []string{catalogKey("sub1-renamed-since", "local-1"), catalogKey("sub1", "local-1"), catalogKey("sub1", "local-1")}},
	} {
		for _, kept := range []bool{false, true} {
			client := newDroppingScopeFake()
			client.subusers = []models.Subuser{{Id: 1, Username: "sub1", Email: "sub1@example.com"}}
			client.scopesBy[catalogKey("sub1", "local-1")] = []string{"mail.send", "user.profile.read"}
			if kept {
				client.kept["mail.send"] = struct{}{}
			}
			sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
			require.NoError(t, err)
			principal, err := teammateResource(&models.Teammate{Username: "local-1", Email: "local-1@example.com"}, sub1ResourceID, c.storedSubuser)
			require.NoError(t, err)

			_, err = newScopeBuilder(client).Revoke(context.Background(), &v2.Grant{Principal: principal, Entitlement: scopeEntitlementFor(t, "mail.send")})

			if kept {
				require.Equal(t, codes.FailedPrecondition, status.Code(err), c.name)
			} else {
				require.NoError(t, err, c.name)
			}
			require.Equal(t, []string{catalogKey("sub1", "local-1")}, client.writes, c.name)
			require.Equal(t, c.wantReads, client.reads, c.name)
			require.Equal(t, []string{"mail.send", "user.profile.read"}, client.scopesBy[catalogKey("", "alice@example.com")], "the parent teammate is untouched")
		}
	}
}
