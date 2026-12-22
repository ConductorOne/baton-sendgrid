package connector

import (
	"context"
	"slices"
	"testing"

	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"
	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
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

	// scopes/scopesErr drive the builder's own GetScopes method (do NOT rely
	// on the embedded fake's fields).
	scopes    []string
	scopesErr error
}

// GetScopes backs scopeBuilder.List's catalog fetch; owning the method (not
// the embedded interface) lets List tests drive the catalog directly.
func (f *scopeStateFake) GetScopes(_ context.Context) ([]string, error) {
	if f.scopesErr != nil {
		return nil, f.scopesErr
	}
	return f.scopes, nil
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
	sb := newScopeBuilder(client, false, false)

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
	sb := newScopeBuilder(client, false, false)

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
	sb := newScopeBuilder(client, false, false)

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
	client := &scopeStateFake{
		scopes: []string{"mail.send", "sso.settings.read", "alerts.read"}, // alerts.read is in the floor too
	}

	sb := newScopeBuilder(client, false, false)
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
	client := &scopeStateFake{
		scopes: append([]string{"mail.send", "sso.settings.read"}, flags...),
	}

	sb := newScopeBuilder(client, false, false)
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

		rv, _, err := newScopeBuilder(client, false, false).List(ctx, nil, rs.SyncOpAttrs{})

		require.Error(t, err, code.String())
		require.Equal(t, code, status.Code(err), code.String())
		require.Empty(t, rv, code.String())
		require.Equal(t, 1, client.scopesCalls, code.String())
		require.Empty(t, logsAtLevel(logs, zapcore.WarnLevel), code.String())
	}
}

// TestScopeBuilder_List_LiveScopesEmptyUsesStaticAndObserved proves an empty
// GET /v3/scopes response is a valid catalog: the List succeeds with the
// static floor plus the scopes observed on teammates.
func TestScopeBuilder_List_LiveScopesEmptyUsesStaticAndObserved(t *testing.T) {
	client := newCatalogFake()
	client.scopes = []string{}

	got := listScopeCatalog(t, newScopeBuilder(client, false, false))

	for scope := range SendGridScopes {
		require.Contains(t, got, string(scope))
	}
	require.Contains(t, got, "zz.offcatalog.parent.read")
	require.Contains(t, got, "zz.offcatalog.sub.read")
	require.NotContains(t, got, "zz.live.only.read")
	require.Len(t, got, len(SendGridScopes)+2)
	require.Equal(t, 1, client.scopesCalls)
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
// so scope catalog tests can model parent and sub-account teammates holding
// different scopes.
type catalogFake struct {
	fakeSendGridClient

	// teammateScopesBy maps catalogKey(onBehalfOf, username) to the scopes
	// GetSpecificTeammate reports; a missing key is a 404.
	teammateScopesBy map[string][]string
	// listErrBy fails GetTeammates for the given on-behalf-of value.
	listErrBy map[string]error
	// detailErr fails every GetSpecificTeammate call.
	detailErr error

	detailCalls []string
	scopesCalls int
}

func catalogKey(onBehalfOf sgclient.OnBehalfOf, username string) string {
	return string(onBehalfOf) + "/" + username
}

func (f *catalogFake) GetTeammates(ctx context.Context, pToken *pagination.Token, onBehalfOf sgclient.OnBehalfOf) ([]*models.Teammate, string, error) {
	if err := f.listErrBy[string(onBehalfOf)]; err != nil {
		return nil, "", err
	}
	return f.fakeSendGridClient.GetTeammates(ctx, pToken, onBehalfOf)
}

func (f *catalogFake) GetScopes(ctx context.Context) ([]string, error) {
	f.scopesCalls++
	return f.fakeSendGridClient.GetScopes(ctx)
}

func (f *catalogFake) GetSpecificTeammate(_ context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	f.detailCalls = append(f.detailCalls, catalogKey(onBehalfOf, string(username)))
	if f.detailErr != nil {
		return nil, f.detailErr
	}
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

// drainScopeList calls List as the syncer does, passing each next page token
// back with one shared session, until the token is empty or a call fails.
func drainScopeList(t *testing.T, sb *scopeBuilder) ([]*v2.Resource, error) {
	t.Helper()

	session := newFakeSessionStore()
	var all []*v2.Resource
	token := ""
	for range 200 {
		rv, results, err := sb.List(context.Background(), nil, rs.SyncOpAttrs{PageToken: pagination.Token{Token: token}, Session: session})
		if err != nil {
			return all, err
		}
		all = append(all, rv...)
		if results.NextPageToken == "" {
			return all, nil
		}
		require.NotEqual(t, token, results.NextPageToken, "next page token did not change")
		token = results.NextPageToken
	}
	t.Fatal("scopeBuilder.List did not terminate within 200 pages")
	return nil, nil
}

func listScopeCatalog(t *testing.T, sb *scopeBuilder) map[string]struct{} {
	t.Helper()

	rv, err := drainScopeList(t, sb)
	require.NoError(t, err)

	got := make(map[string]struct{}, len(rv))
	for _, r := range rv {
		got[r.Id.Resource] = struct{}{}
	}
	return got
}

// TestScopeBuilder_List_AddsScopesGrantedToTeammates proves a scope granted to
// a parent or sub-account teammate is in the catalog even when it is absent
// from the static floor and GET /v3/scopes, so its grant resolves to an
// "assigned" entitlement. Non-grantable flags on teammates stay out.
func TestScopeBuilder_List_AddsScopesGrantedToTeammates(t *testing.T) {
	client := newCatalogFake()

	got := listScopeCatalog(t, newScopeBuilder(client, false, false))

	require.Contains(t, got, "zz.offcatalog.parent.read", "parent teammate scope outside both catalogs")
	require.Contains(t, got, "zz.offcatalog.sub.read", "sub-account teammate scope outside both catalogs")
	require.Contains(t, got, "zz.live.only.read")
	require.Contains(t, got, "billing.read")
	for _, flag := range []string{"2fa_exempt", "ui.provision", "sender_verification_legacy"} {
		require.NotContains(t, got, flag)
	}
	require.Len(t, got, len(SendGridScopes)+3, "floor + live-only + two off-catalog scopes")

	// The parent admin is read once at parent scope, never again under the
	// subuser; the sub-account teammate is read with on-behalf-of, the same
	// request teammateBuilder.Grants issues for it.
	require.ElementsMatch(t, []string{catalogKey("", "admin-1"), catalogKey("sub1", "local-1")}, client.detailCalls)
}

// TestScopeBuilder_List_IgnoreSubusersSkipsSubuserTeammates proves the catalog
// follows the subuser filter: when subusers are ignored, their teammates are
// not emitted and their scopes are not read.
func TestScopeBuilder_List_IgnoreSubusersSkipsSubuserTeammates(t *testing.T) {
	client := newCatalogFake()

	got := listScopeCatalog(t, newScopeBuilder(client, true, false))

	require.Contains(t, got, "zz.offcatalog.parent.read")
	require.NotContains(t, got, "zz.offcatalog.sub.read")
	require.Equal(t, []string{catalogKey("", "admin-1")}, client.detailCalls)
}

// TestScopeBuilder_List_SubuserTeammatesForbiddenIsSkipped mirrors
// teammateBuilder.listSubuserTeammates: a 403 listing a subuser's teammates
// skips that subuser instead of failing the catalog.
func TestScopeBuilder_List_SubuserTeammatesForbiddenIsSkipped(t *testing.T) {
	client := newCatalogFake()
	client.listErrBy = map[string]error{"sub1": status.Error(codes.PermissionDenied, "403 Forbidden")}

	got := listScopeCatalog(t, newScopeBuilder(client, false, false))

	require.Contains(t, got, "zz.offcatalog.parent.read")
	require.NotContains(t, got, "zz.offcatalog.sub.read")
}

// TestScopeBuilder_List_TeammateReadErrorPropagates proves a failed teammate
// read fails the catalog rather than silently dropping that teammate's scopes
// (which would leave its grants without entitlements), and that a 403 on the
// read is not mistaken for the tolerated 403 on the subuser listing.
func TestScopeBuilder_List_TeammateReadErrorPropagates(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.PermissionDenied} {
		client := newCatalogFake()
		client.detailErr = status.Error(code, "teammate read failed")

		rv, err := drainScopeList(t, newScopeBuilder(client, false, false))
		require.Error(t, err, code.String())
		require.ErrorIs(t, err, client.detailErr, code.String())
		require.NotContains(t, resourceIDs(rv), "zz.offcatalog.parent.read", code.String())
	}

	// A 403 on a sub-account teammate's read propagates too, with its code.
	readErr := status.Error(codes.PermissionDenied, "403 Forbidden")
	sub := &subuserReadErrFake{catalogFake: newCatalogFake(), err: readErr}
	_, err := drainScopeList(t, newScopeBuilder(sub, false, false))
	require.Error(t, err)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	require.Contains(t, err.Error(), "local-1")
}

func resourceIDs(rv []*v2.Resource) map[string]struct{} {
	got := make(map[string]struct{}, len(rv))
	for _, r := range rv {
		got[r.Id.Resource] = struct{}{}
	}
	return got
}

// subuserReadErrFake fails only the sub-account-scoped teammate reads.
type subuserReadErrFake struct {
	*catalogFake
	err error
}

func (f *subuserReadErrFake) GetSpecificTeammate(ctx context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	if onBehalfOf != "" {
		return nil, f.err
	}
	return f.catalogFake.GetSpecificTeammate(ctx, username, onBehalfOf)
}

// TestScopeBuilder_List_SubuserTeammateReadOnceUnderFirstSubuser proves a
// sub-account teammate listed under two subusers is read once, under the
// first, where teammateBuilder emits it, and that a failed read there fails
// the walk with its code, naming the teammate and the subuser.
func TestScopeBuilder_List_SubuserTeammateReadOnceUnderFirstSubuser(t *testing.T) {
	newFake := func(failing ...sgclient.OnBehalfOf) *oboReadErrFake {
		client := newCatalogFake()
		local := client.subuserTeammates["sub1"][1]
		client.subusers = append(client.subusers, models.Subuser{Id: 2, Username: "sub2", Email: "sub2@example.com"})
		client.subuserTeammates["sub2"] = []*models.Teammate{local}
		client.teammateScopesBy[catalogKey("sub2", "local-1")] = []string{"mail.send", "zz.offcatalog.sub.read"}
		errs := make(map[sgclient.OnBehalfOf]error)
		for _, obo := range failing {
			errs[obo] = status.Error(codes.Unavailable, "503 Service Unavailable")
		}
		return &oboReadErrFake{catalogFake: client, errs: errs}
	}

	client := newFake()
	got := listScopeCatalog(t, newScopeBuilder(client, false, false))
	require.Contains(t, got, "zz.offcatalog.sub.read")
	require.ElementsMatch(t, []string{catalogKey("", "admin-1"), catalogKey("sub1", "local-1")}, client.detailCalls)

	// The read under sub2 is never made, so its failure does not matter.
	got = listScopeCatalog(t, newScopeBuilder(newFake("sub2"), false, false))
	require.Contains(t, got, "zz.offcatalog.sub.read")

	_, err := drainScopeList(t, newScopeBuilder(newFake("sub1"), false, false))
	require.Error(t, err)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Contains(t, err.Error(), "teammate local-1 of subuser sub1")
}

// oboReadErrFake fails teammate reads made on behalf of the given subusers.
type oboReadErrFake struct {
	*catalogFake
	errs map[sgclient.OnBehalfOf]error
}

func (f *oboReadErrFake) GetSpecificTeammate(ctx context.Context, username sgclient.Username, onBehalfOf sgclient.OnBehalfOf) (*models.TeammateScope, error) {
	if err := f.errs[onBehalfOf]; err != nil {
		return nil, err
	}
	return f.catalogFake.GetSpecificTeammate(ctx, username, onBehalfOf)
}

// TestScopeBuilder_List_TeammateRemovedSinceListingIsSkipped proves a teammate
// deleted between the listing and its read (404) contributes no scopes and
// does not fail the catalog.
func TestScopeBuilder_List_TeammateRemovedSinceListingIsSkipped(t *testing.T) {
	client := newCatalogFake()
	delete(client.teammateScopesBy, catalogKey("sub1", "local-1"))

	got := listScopeCatalog(t, newScopeBuilder(client, false, false))

	require.Contains(t, got, "zz.offcatalog.parent.read")
	require.NotContains(t, got, "zz.offcatalog.sub.read")
}

// uniqueResources drops scope resources re-emitted on a later page, as the
// syncer's store does by keeping one row per resource ID.
func uniqueResources(rv []*v2.Resource) []*v2.Resource {
	seen := make(map[string]struct{}, len(rv))
	out := make([]*v2.Resource, 0, len(rv))
	for _, r := range rv {
		if _, ok := seen[r.Id.Resource]; ok {
			continue
		}
		seen[r.Id.Resource] = struct{}{}
		out = append(out, r)
	}
	return out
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

// TestScopeGrants_SubaccountScopesOutsideBothCatalogsResolve runs the teammate
// List (parent and subuser) and Grants as the syncer does, with the expected
// subuser_access 403, and proves every scope grant resolves to an "assigned"
// entitlement, including scopes absent from the floor and GET /v3/scopes.
func TestScopeGrants_SubaccountScopesOutsideBothCatalogsResolve(t *testing.T) {
	ctx := context.Background()
	client := &subuserAccessForbiddenFake{catalogFake: newCatalogFake()}

	// Entitlement IDs exactly as the syncer stores them: scopeBuilder.List,
	// then scopeBuilder.Entitlements for each listed scope.
	sb := newScopeBuilder(client, false, false)
	scopes, err := drainScopeList(t, sb)
	require.NoError(t, err)
	scopes = uniqueResources(scopes)
	entitlementIDs := make(map[string]struct{}, len(scopes))
	for _, scope := range scopes {
		ents, _, err := sb.Entitlements(ctx, scope, rs.SyncOpAttrs{})
		require.NoError(t, err)
		for _, e := range ents {
			entitlementIDs[e.GetId()] = struct{}{}
		}
	}
	require.Len(t, entitlementIDs, len(scopes), "one entitlement per scope resource")

	session := newFakeSessionStore()
	tb := newTeammateBuilder(client, false)
	teammates := drainTeammateList(t, tb, nil, session)
	sub1ResourceID, err := rs.NewResourceID(subuserResourceType, 1)
	require.NoError(t, err)
	teammates = append(teammates, drainTeammateList(t, tb, sub1ResourceID, session)...)
	teammates = slices.DeleteFunc(teammates, func(r *v2.Resource) bool { return r.Id.ResourceType != teammateResourceType.Id })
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
