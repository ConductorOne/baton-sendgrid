package connector

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"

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

// fakeSessionStore is a minimal in-memory sessions.SessionStore, sufficient
// to exercise the Get/Set pairs teammateBuilder uses to dedupe across
// separate List() calls within a single sync.
type fakeSessionStore struct {
	data map[string][]byte
}

func newFakeSessionStore() *fakeSessionStore {
	return &fakeSessionStore{data: map[string][]byte{}}
}

func (f *fakeSessionStore) Get(_ context.Context, key string, _ ...sessions.SessionStoreOption) ([]byte, bool, error) {
	v, ok := f.data[key]
	return v, ok, nil
}

func (f *fakeSessionStore) GetMany(_ context.Context, keys []string, _ ...sessions.SessionStoreOption) (map[string][]byte, []string, error) {
	found := map[string][]byte{}
	var missing []string
	for _, k := range keys {
		if v, ok := f.data[k]; ok {
			found[k] = v
		} else {
			missing = append(missing, k)
		}
	}
	return found, missing, nil
}

func (f *fakeSessionStore) Set(_ context.Context, key string, value []byte, _ ...sessions.SessionStoreOption) error {
	f.data[key] = value
	return nil
}

func (f *fakeSessionStore) SetMany(_ context.Context, values map[string][]byte, _ ...sessions.SessionStoreOption) error {
	for k, v := range values {
		f.data[k] = v
	}
	return nil
}

func (f *fakeSessionStore) Delete(_ context.Context, key string, _ ...sessions.SessionStoreOption) error {
	delete(f.data, key)
	return nil
}

func (f *fakeSessionStore) Clear(_ context.Context, _ ...sessions.SessionStoreOption) error {
	f.data = map[string][]byte{}
	return nil
}

func (f *fakeSessionStore) GetAll(_ context.Context, _ string, _ ...sessions.SessionStoreOption) (map[string][]byte, string, error) {
	return f.data, "", nil
}

// fakeSendGridClient is a minimal, page_size=1-forcing implementation of
// SendGridClient used to exercise teammateBuilder.List's two flows (no
// parent vs. a subuser parent) without hitting the real SendGrid API.
type fakeSendGridClient struct {
	SendGridClient

	globalTeammates []*models.Teammate
	subusers        []models.Subuser
	// subuserTeammates maps subuser username -> teammates visible to it via on-behalf-of.
	subuserTeammates map[string][]*models.Teammate

	subAccess    []*models.TeammateSubuser
	subAccessErr error

	// scopes/scopesErr drive GetScopes (the v3/scopes catalog fetch).
	scopes    []string
	scopesErr error

	// teammateScopes/teammateScopesErr drive GetSpecificTeammate's scope
	// payload; when teammateScopes is nil the teammate is looked up in
	// globalTeammates.
	teammateScopes    []string
	teammateScopesErr error
}

// GetScopes backs scopeBuilder.List's catalog fetch.
func (f *fakeSendGridClient) GetScopes(_ context.Context) ([]string, error) {
	if f.scopesErr != nil {
		return nil, f.scopesErr
	}
	return f.scopes, nil
}

func (f *fakeSendGridClient) GetTeammatesSubAccess(_ context.Context, _ sgclient.Username, pToken *pagination.Token, _ sgclient.OnBehalfOf) ([]*models.TeammateSubuser, string, error) {
	if f.subAccessErr != nil {
		return nil, "", f.subAccessErr
	}
	return pageOneAtATime(f.subAccess, pToken)
}

func (f *fakeSendGridClient) GetTeammates(_ context.Context, pToken *pagination.Token, onBehalfOf sgclient.OnBehalfOf) ([]*models.Teammate, string, error) {
	list := f.globalTeammates
	if onBehalfOf != "" {
		list = f.subuserTeammates[string(onBehalfOf)]
	}

	return pageOneAtATime(list, pToken)
}

func (f *fakeSendGridClient) GetSubusers(_ context.Context, pToken *pagination.Token) ([]models.Subuser, string, error) {
	return pageOneAtATime(f.subusers, pToken)
}

func (f *fakeSendGridClient) GetSubuserUsernameByID(_ context.Context, subuserID string) (string, error) {
	for _, su := range f.subusers {
		if strconv.Itoa(su.Id) == subuserID {
			return su.Username, nil
		}
	}
	return "", fmt.Errorf("subuser %s not found", subuserID)
}

// GetSpecificTeammate backs isParentScopeTeammate's dedup check: onBehalfOf
// "" means "does this username exist at parent scope", answered against
// globalTeammates, mirroring the real API's 404-for-missing behavior.
// teammateScopes, when non-nil, overrides the scope payload (and the username
// is echoed from the request); teammateScopesErr short-circuits with the
// error. When both are unset the teammate is looked up in globalTeammates.
func (f *fakeSendGridClient) GetSpecificTeammate(_ context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	if f.teammateScopesErr != nil {
		return nil, f.teammateScopesErr
	}
	if f.teammateScopes != nil {
		return &models.TeammateScope{
			Teammate: models.Teammate{Username: string(username)},
			Scopes:   f.teammateScopes,
		}, nil
	}
	for _, tm := range f.globalTeammates {
		if tm.Username == string(username) {
			return &models.TeammateScope{Teammate: *tm}, nil
		}
	}
	for _, tm := range f.subuserTeammates[string(onBehalfOf)] {
		if tm.Username == string(username) {
			return &models.TeammateScope{Teammate: *tm}, nil
		}
	}
	return nil, status.Error(codes.NotFound, "teammate does not exist")
}

// pageOneAtATime always returns exactly one item per call, forcing the same
// multi-page code path the review checklist requires validating (see
// build-pagination.md: "verified pagination works by temporarily setting
// page_size=1").
func pageOneAtATime[T any](items []T, pToken *pagination.Token) ([]T, string, error) {
	offset := 0
	if pToken.Token != "" {
		var err error
		offset, err = strconv.Atoi(pToken.Token)
		if err != nil {
			return nil, "", err
		}
	}

	if offset >= len(items) {
		return nil, "", nil
	}

	next := ""
	if offset+1 < len(items) {
		next = strconv.Itoa(offset + 1)
	}

	return items[offset : offset+1], next, nil
}

// drainTeammateList repeatedly calls List with the given parent (nil for the
// root/no-parent flow, or a subuser's ResourceId for the child flow) until
// pagination terminates, guarding against an infinite loop. session may be
// nil (matching production calls where no session is configured) or shared
// across multiple drainTeammateList calls to simulate cross-subuser session
// state within one sync.
func drainTeammateList(t *testing.T, tb *teammateBuilder, parentResourceID *v2.ResourceId, session sessions.SessionStore) []*v2.Resource {
	t.Helper()

	var all []*v2.Resource
	token := ""
	for i := 0; i < 50; i++ {
		resources, results, err := tb.List(context.Background(), parentResourceID, rs.SyncOpAttrs{PageToken: pagination.Token{Token: token}, Session: session})
		require.NoError(t, err)
		all = append(all, resources...)

		if results.NextPageToken == "" {
			return all
		}
		require.NotEqual(t, token, results.NextPageToken, "next page token did not change — would infinite loop")
		token = results.NextPageToken
	}

	t.Fatal("teammateBuilder.List did not terminate within 50 pages")
	return nil
}

func TestTeammateBuilder_List_RootTeammates(t *testing.T) {
	client := &fakeSendGridClient{
		globalTeammates: []*models.Teammate{
			{Username: "global-admin", Email: "global-admin@example.com"},
			{Username: "global-viewer", Email: "global-viewer@example.com"},
		},
	}

	tb := newTeammateBuilder(client, false)
	resources := drainTeammateList(t, tb, nil, nil)

	require.Len(t, resources, 2)
	for _, r := range resources {
		require.Nil(t, r.ParentResourceId, "root-flow teammates must not have a parent resource")
	}
}

func TestTeammateBuilder_List_SubuserTeammates(t *testing.T) {
	client := &fakeSendGridClient{
		globalTeammates: []*models.Teammate{
			{Username: "global-admin", Email: "global-admin@example.com"},
		},
		subusers: []models.Subuser{
			{Id: 1, Username: "sub1", Email: "sub1@example.com"},
		},
		subuserTeammates: map[string][]*models.Teammate{
			// global-admin also has access to sub1 — must NOT be re-emitted
			// under sub1's parent.
			"sub1": {
				{Username: "global-admin", Email: "global-admin@example.com"},
				{Username: "local-1", Email: "local-1@example.com"},
			},
		},
	}

	tb := newTeammateBuilder(client, false)

	sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)

	resources := drainTeammateList(t, tb, sub1ResourceID, nil)

	require.Len(t, resources, 1, "global-admin must be deduped, only local-1 should be emitted")
	require.Equal(t, "local-1", resources[0].Id.Resource)
	require.NotNil(t, resources[0].ParentResourceId)
	require.Equal(t, subuserResourceType.Id, resources[0].ParentResourceId.ResourceType)
	require.Equal(t, "1", resources[0].ParentResourceId.Resource)
}

// TestTeammateBuilder_List_TeammateRestrictedToMultipleSubusers covers a
// teammate whose subuser_access spans a group of Subusers (a documented
// SendGrid feature — see GetTeammateSubuserAccess), rather than the parent
// account or a single Subuser. Without dedup across subusers within the
// sync, this teammate's username would be emitted once per subuser with the
// same resource ID but a different ParentResourceId, producing conflicting
// resources.
func TestTeammateBuilder_List_TeammateRestrictedToMultipleSubusers(t *testing.T) {
	client := &fakeSendGridClient{
		subusers: []models.Subuser{
			{Id: 1, Username: "sub1", Email: "sub1@example.com"},
			{Id: 2, Username: "sub2", Email: "sub2@example.com"},
		},
		subuserTeammates: map[string][]*models.Teammate{
			// restricted-1 is not a parent-scope teammate, but has access to
			// both sub1 and sub2 (subuser_access lists more than one).
			"sub1": {
				{Username: "restricted-1", Email: "restricted-1@example.com"},
			},
			"sub2": {
				{Username: "restricted-1", Email: "restricted-1@example.com"},
			},
		},
	}

	tb := newTeammateBuilder(client, false)
	session := newFakeSessionStore()

	sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)
	sub2ResourceID, err := rs.NewResourceID(subuserResourceType, 2)
	require.NoError(t, err)

	sub1Resources := drainTeammateList(t, tb, sub1ResourceID, session)
	sub2Resources := drainTeammateList(t, tb, sub2ResourceID, session)

	require.Len(t, sub1Resources, 1, "restricted-1 should be emitted under the first subuser encountered")
	require.Equal(t, "restricted-1", sub1Resources[0].Id.Resource)
	require.Equal(t, "1", sub1Resources[0].ParentResourceId.Resource)

	require.Empty(t, sub2Resources, "restricted-1 must not be re-emitted under a second subuser with a conflicting ParentResourceId")
}

func TestTeammateBuilder_Grants_SubuserAccessForbidden(t *testing.T) {
	client := &fakeSendGridClient{
		subusers: []models.Subuser{
			{Id: 1, Username: "sub1", Email: "sub1@example.com"},
		},
		subuserTeammates: map[string][]*models.Teammate{
			"sub1": {
				{Username: "local-1", Email: "local-1@example.com"},
			},
		},
		subAccessErr: status.Error(codes.PermissionDenied, "403 Forbidden"),
	}

	sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)

	resource, err := teammateResource(&models.Teammate{Username: "local-1", Email: "local-1@example.com"}, sub1ResourceID, "sub1")
	require.NoError(t, err)

	tb := newTeammateBuilder(client, false)
	grants, results, err := tb.Grants(context.Background(), resource, rs.SyncOpAttrs{PageToken: pagination.Token{}})

	require.NoError(t, err, "a 403 from subuser_access must not abort Grants for a subuser-only teammate")
	require.Empty(t, grants)
	require.Equal(t, "", results.NextPageToken)
}

func TestTeammateBuilder_Grants_SubuserAccessOtherErrorPropagates(t *testing.T) {
	client := &fakeSendGridClient{
		subusers: []models.Subuser{
			{Id: 1, Username: "sub1", Email: "sub1@example.com"},
		},
		subuserTeammates: map[string][]*models.Teammate{
			"sub1": {
				{Username: "local-1", Email: "local-1@example.com"},
			},
		},
		subAccessErr: status.Error(codes.Unavailable, "upstream unavailable"),
	}

	sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)

	resource, err := teammateResource(&models.Teammate{Username: "local-1", Email: "local-1@example.com"}, sub1ResourceID, "sub1")
	require.NoError(t, err)

	tb := newTeammateBuilder(client, false)
	_, _, err = tb.Grants(context.Background(), resource, rs.SyncOpAttrs{PageToken: pagination.Token{}})

	require.Error(t, err, "only PermissionDenied should be tolerated, other errors must still propagate")
}

// scopeCallRecorder records whether the scope lookup was attempted.
type scopeCallRecorder struct {
	fakeSendGridClient
	called bool
}

func (f *scopeCallRecorder) GetSpecificTeammate(_ context.Context, _ sgclient.Username, _ sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	f.called = true
	return &models.TeammateScope{Teammate: models.Teammate{Username: "u1"}, Scopes: []string{"mail.send"}}, nil
}

// Scope grants are cross-type. When scope is excluded from the sync filter the
// connector must not even make the per-teammate scope lookup. Subuser grants
// are unaffected: teammates own those.
func TestTeammateBuilder_Grants_SkipScopeResourceType(t *testing.T) {
	ctx := context.Background()
	res, err := teammateResource(&models.Teammate{Username: "u1", Email: "u1@example.com"}, nil, "")
	require.NoError(t, err)

	filtered := &scopeCallRecorder{}
	tb := newTeammateBuilder(filtered, true)
	grants, _, err := tb.Grants(ctx, res, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.False(t, filtered.called, "scope lookup must be skipped when scope is filtered out")
	for _, g := range grants {
		require.NotEqual(t, scopeResourceType.Id, g.GetEntitlement().GetResource().GetId().GetResourceType())
	}

	inScope := &scopeCallRecorder{}
	tb = newTeammateBuilder(inScope, false)
	_, _, err = tb.Grants(ctx, res, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.True(t, inScope.called, "scope lookup must run when scope is in the sync filter")
}

// logCapture is a minimal in-memory zapcore.Core recording every entry with
// its fields, so tests can assert on the Debug logs the builder emits
// (zaptest/observer is not vendored in this repo).
type logEntry struct {
	level   zapcore.Level
	message string
	fields  *zapcore.MapObjectEncoder
}

type logCapture struct {
	zapcore.LevelEnabler
	entries []logEntry
}

func (c *logCapture) Enabled(_ zapcore.Level) bool { return true }
func (c *logCapture) With(_ []zapcore.Field) zapcore.Core {
	return c
}
func (c *logCapture) Check(ent zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	return ce.AddCore(ent, c)
}
func (c *logCapture) Write(ent zapcore.Entry, fields []zapcore.Field) error {
	m := zapcore.NewMapObjectEncoder()
	for _, f := range fields {
		f.AddTo(m)
	}
	c.entries = append(c.entries, logEntry{level: ent.Level, message: ent.Message, fields: m})
	return nil
}
func (c *logCapture) Sync() error { return nil }

// TestTeammateBuilder_Grants_EmitsEveryReportedScope proves every scope
// SendGrid reports on a teammate yields a grant, including email_testing
// (absent from the static floor and the fixture's GET /v3/scopes list) and
// billing.create (in the floor, absent from that list).
func TestTeammateBuilder_Grants_EmitsEveryReportedScope(t *testing.T) {
	logs := &logCapture{LevelEnabler: zapcore.DebugLevel}
	ctx := ctxzap.ToContext(context.Background(), zap.New(logs))

	reported := []string{
		"sso.settings.read", "sso.settings.update",
		"teammates.read", "teammates.update",
		"mail_settings.read",
		"asm.groups.suppressions.read",
		"tracking_settings.read",
		"user.profile",
		"design_library.read",
		"partner_settings.read",
		"ips.read",
		"email_testing",
		"marketing.read",
		"recipients.erasejob.read",
		"messages.read",
		"billing.create",
	}
	client := &fakeSendGridClient{
		teammateScopes: reported,
		// Deliberately narrow live catalog: none of the reported scopes above
		// is required to be in it — grant emission is gated by nothing.
		scopes: []string{"alerts.read", "mail.send"},
	}

	resource, err := teammateResource(&models.Teammate{Username: "audited-admin", Email: "audited-admin@example.com"}, nil, "")
	require.NoError(t, err)

	tb := newTeammateBuilder(client, false)
	grants, _, err := tb.Grants(ctx, resource, rs.SyncOpAttrs{PageToken: pagination.Token{}})
	require.NoError(t, err)

	require.Len(t, grants, len(reported), "one grant per reported scope")

	emitted := make(map[string]struct{}, len(grants))
	for _, g := range grants {
		scopeID := g.GetEntitlement().GetResource().GetId().GetResource()
		emitted[scopeID] = struct{}{}
		require.Equal(t, scopeResourceType.Id, g.GetEntitlement().GetResource().GetId().GetResourceType())
	}
	for _, scope := range reported {
		require.Contains(t, emitted, scope, "scope %s must be emitted as a grant", scope)
	}
	require.Contains(t, emitted, "email_testing", "scope absent from both the floor and the live list must still be emitted")

	for _, e := range logs.entries {
		require.NotEqual(t, "baton-sendgrid: skipping unknown scope", e.message, "no reported scope is skipped")
	}
}

// TestTeammateBuilder_Grants_ExcludesPseudoFlags proves the only scopes not
// emitted are the non-grantable state flags, logged once per teammate at
// Debug.
func TestTeammateBuilder_Grants_ExcludesPseudoFlags(t *testing.T) {
	logs := &logCapture{LevelEnabler: zapcore.DebugLevel}
	ctx := ctxzap.ToContext(context.Background(), zap.New(logs))

	client := &fakeSendGridClient{
		teammateScopes: []string{
			"2fa_exempt",
			"2fa_required",
			"sender_verification_eligible",
			"sender_verification_legacy",
			"signup.trigger_confirmation",
			"ui.read",
			"mail.send",
		},
	}

	resource, err := teammateResource(&models.Teammate{Username: "flagged", Email: "flagged@example.com"}, nil, "")
	require.NoError(t, err)

	tb := newTeammateBuilder(client, false)
	grants, _, err := tb.Grants(ctx, resource, rs.SyncOpAttrs{PageToken: pagination.Token{}})
	require.NoError(t, err)

	require.Len(t, grants, 1, "exactly one grantable scope in the fixture")
	require.Equal(t, "mail.send", grants[0].GetEntitlement().GetResource().GetId().GetResource())

	const exclusionMsg = "baton-sendgrid: excluding non-grantable scopes"
	var exclusionEntries []logEntry
	for _, e := range logs.entries {
		if e.message == exclusionMsg {
			exclusionEntries = append(exclusionEntries, e)
		}
	}
	require.Len(t, exclusionEntries, 1, "exactly one exclusion Debug line per teammate")

	raw, ok := exclusionEntries[0].fields.Fields["scopes"].([]interface{})
	require.True(t, ok, "exclusion log must carry the scopes field, got %v", exclusionEntries[0].fields.Fields)
	scopes := make([]string, 0, len(raw))
	for _, v := range raw {
		s, ok := v.(string)
		require.True(t, ok, "scopes entries must be strings, got %v", v)
		scopes = append(scopes, s)
	}
	require.Equal(t,
		[]string{"2fa_exempt", "2fa_required", "sender_verification_eligible", "sender_verification_legacy", "signup.trigger_confirmation", "ui.read"},
		scopes)
}

// listedScopes returns the scope resource IDs among a List call's resources.
func listedScopes(rv []*v2.Resource) []string {
	var scopes []string
	for _, r := range rv {
		if r.Id.ResourceType == scopeResourceType.Id {
			scopes = append(scopes, r.Id.Resource)
		}
	}
	return scopes
}

// TestTeammateBuilder_List_ReturnsScopesOfEmittedTeammates proves each List
// page returns, next to its teammates, the grantable scopes outside the static
// floor that exactly those teammates hold, read under the on-behalf-of Grants
// uses, sorted and once each, and that the page token follows the teammate
// listing only.
func TestTeammateBuilder_List_ReturnsScopesOfEmittedTeammates(t *testing.T) {
	client := newCatalogFake()
	client.teammateScopesBy[catalogKey("", "admin-1")] = []string{"zz.b.read", "zz.a.read", "mail.send", "zz.a.read", "2fa_exempt", "ui.provision"}
	client.globalTeammates = append(client.globalTeammates, &models.Teammate{Username: "admin-2", Email: "admin-2@example.com"})
	tb := newTeammateBuilder(client, false)
	ctx := context.Background()

	rv, results, err := tb.List(ctx, nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.Equal(t, []string{"zz.a.read", "zz.b.read"}, listedScopes(rv))
	require.Len(t, rv, 3)
	require.Equal(t, "1", results.NextPageToken, "one of two teammates listed, so the next offset is 1")
	require.Equal(t, []string{catalogKey("", "admin-1")}, client.detailCalls)

	// The subuser page reads only the teammate it emits, on its behalf; the
	// parent admin listed there is not emitted and not read under the subuser.
	client.detailCalls = nil
	sub1, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)
	session := newFakeSessionStore()
	var scopes []string
	for token := ""; ; {
		rv, results, err := tb.List(ctx, sub1, rs.SyncOpAttrs{PageToken: pagination.Token{Token: token}, Session: session})
		require.NoError(t, err)
		scopes = append(scopes, listedScopes(rv)...)
		if token = results.NextPageToken; token == "" {
			break
		}
	}
	require.Equal(t, []string{"zz.offcatalog.sub.read"}, scopes)
	require.NotContains(t, client.detailCalls, catalogKey("sub1", "admin-1"))
	require.Contains(t, client.detailCalls, catalogKey("sub1", "local-1"))
}

// TestTeammateBuilder_List_TeammateScopeReadErrors proves a 404 on a
// teammate's read emits the teammate with no scopes, and any other error
// fails the page with its gRPC code, naming the teammate and subuser once.
func TestTeammateBuilder_List_TeammateScopeReadErrors(t *testing.T) {
	ctx := context.Background()
	sub1, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)

	client := newCatalogFake()
	delete(client.teammateScopesBy, catalogKey("sub1", "local-1"))
	rv := drainTeammateList(t, newTeammateBuilder(client, false), sub1, newFakeSessionStore())
	require.Len(t, rv, 1)
	require.Equal(t, "local-1", rv[0].Id.Resource)

	for _, code := range []codes.Code{codes.Unavailable, codes.PermissionDenied, codes.Unauthenticated} {
		client := &oboReadErrFake{catalogFake: newCatalogFake(), errs: map[sgclient.OnBehalfOf]error{"sub1": status.Error(code, "read failed")}}
		tb := newTeammateBuilder(client, false)
		var err error
		for token := ""; err == nil; {
			var results *rs.SyncOpResults
			_, results, err = tb.List(ctx, sub1, rs.SyncOpAttrs{PageToken: pagination.Token{Token: token}, Session: newFakeSessionStore()})
			if err == nil {
				require.NotEmpty(t, results.NextPageToken, "the page reading local-1 must fail")
				token = results.NextPageToken
			}
		}
		require.Equal(t, code, status.Code(err), code.String())
		require.Equal(t, 1, strings.Count(err.Error(), "teammate local-1 of subuser sub1"), err.Error())
		require.Equal(t, 1, strings.Count(err.Error(), "baton-sendgrid:"), err.Error())
	}
}

// TestTeammateBuilder_List_ScopeNotSyncedReadsNoScopes proves List makes no
// teammate read for scopes and returns no scope resource when scope is
// excluded from the sync.
func TestTeammateBuilder_List_ScopeNotSyncedReadsNoScopes(t *testing.T) {
	client := newCatalogFake()
	rv := drainTeammateList(t, newTeammateBuilder(client, true), nil, nil)
	require.Len(t, rv, 1)
	require.Empty(t, listedScopes(rv))
	require.Empty(t, client.detailCalls)
}

// onePageFake lists every teammate of a subuser on one page and fails the
// parent-scope check of the usernames in failOnce the first time only.
type onePageFake struct {
	fakeSendGridClient
	failOnce map[string]bool
	checks   []string
}

func (f *onePageFake) GetTeammates(_ context.Context, pToken *pagination.Token, onBehalfOf sgclient.OnBehalfOf) ([]*models.Teammate, string, error) {
	if pToken.Token != "" {
		return nil, "", nil
	}
	list := f.subuserTeammates[string(onBehalfOf)]
	return list, strconv.Itoa(len(list)), nil
}

func (f *onePageFake) GetSpecificTeammate(ctx context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	if onBehalfOf == "" {
		f.checks = append(f.checks, string(username))
		if f.failOnce[string(username)] {
			delete(f.failOnce, string(username))
			return nil, status.Error(codes.Unavailable, "503 Service Unavailable")
		}
	}
	return f.fakeSendGridClient.GetSpecificTeammate(ctx, username, onBehalfOf)
}

// TestTeammateBuilder_List_RetriedSubuserPageEmitsTheSameTeammates proves a
// subuser page that fails on its second teammate's parent-scope check emits
// both teammates when the syncer calls it again with the same token and
// session, and that a page run again after it succeeded emits the same
// teammates without checking them again.
func TestTeammateBuilder_List_RetriedSubuserPageEmitsTheSameTeammates(t *testing.T) {
	ctx := context.Background()
	client := &onePageFake{
		fakeSendGridClient: fakeSendGridClient{
			globalTeammates: []*models.Teammate{{Username: "global-admin", Email: "global-admin@example.com"}},
			subusers:        []models.Subuser{{Id: 1, Username: "sub1", Email: "sub1@example.com"}},
			subuserTeammates: map[string][]*models.Teammate{"sub1": {
				{Username: "local-1", Email: "local-1@example.com"},
				{Username: "global-admin", Email: "global-admin@example.com"},
				{Username: "local-2", Email: "local-2@example.com"},
			}},
		},
		failOnce: map[string]bool{"local-2": true},
	}
	tb := newTeammateBuilder(client, true)
	sub1, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)
	opts := rs.SyncOpAttrs{Session: newFakeSessionStore()}

	_, _, err = tb.List(ctx, sub1, opts)
	require.Equal(t, codes.Unavailable, status.Code(err))

	emitted := func() []string {
		rv, results, err := tb.List(ctx, sub1, opts)
		require.NoError(t, err)
		require.Equal(t, "3", results.NextPageToken)
		var ids []string
		for _, r := range rv {
			ids = append(ids, r.Id.Resource)
		}
		return ids
	}
	require.Equal(t, []string{"local-1", "local-2"}, emitted(), "the retried page")
	require.Equal(t, []string{"local-1", "global-admin", "local-2", "local-2"}, client.checks, "only the failed check is made again")

	require.Equal(t, []string{"local-1", "local-2"}, emitted(), "the page run again")
	require.Len(t, client.checks, 4, "no check is made again")

	// Under a second subuser the same teammates are covered by sub1.
	client.subusers = append(client.subusers, models.Subuser{Id: 2, Username: "sub2", Email: "sub2@example.com"})
	client.subuserTeammates["sub2"] = client.subuserTeammates["sub1"]
	sub2, err := rs.NewResourceID(subuserResourceType, 2)
	require.NoError(t, err)
	rv, _, err := tb.List(ctx, sub2, opts)
	require.NoError(t, err)
	require.Empty(t, rv)
}
