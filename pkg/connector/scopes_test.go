package connector

import (
	"context"
	"errors"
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
	sb := newScopeBuilder(client, false)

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
	sb := newScopeBuilder(client, false)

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
	sb := newScopeBuilder(client, false)

	_, _, err := sb.Grant(ctx, principal, scopeEntitlementFor(t, "api_keys.read"))
	require.NoError(t, err)

	grants, annos, err := sb.Grant(ctx, principal, scopeEntitlementFor(t, "api_keys.read"))
	require.NoError(t, err)
	require.Empty(t, grants)
	require.True(t, annos.Contains(&v2.GrantAlreadyExists{}))
	require.ElementsMatch(t, []string{"alerts.read", "api_keys.read"}, client.live)
	require.Zero(t, client.cachedReads, "the read feeding SetTeammateScopes must bypass the http cache")
}

// TestScopeBuilder_List_UnionFloorAndLive proves the catalog is the sorted
// union of the immutable floor with the live GET /v3/scopes response (AC3,
// I2): a floor-only scope is still listed when live omits it, a live-only
// scope is added, output is sorted by scope string, and there are no
// duplicates.
func TestScopeBuilder_List_UnionFloorAndLive(t *testing.T) {
	client := &scopeStateFake{
		scopes: []string{"mail.send", "sso.settings.read", "alerts.read"}, // alerts.read is in the floor too
	}

	sb := newScopeBuilder(client, false)
	rv, results, err := sb.List(context.Background(), nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.NotNil(t, results)

	var got []string
	for _, r := range rv {
		require.Equal(t, scopeResourceType.Id, r.Id.ResourceType)
		require.Equal(t, string(Scope(r.Id.Resource)), r.Id.Resource, "scope resource ID must be the vendor scope string (I1)")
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

	// The union must be a superset of the floor (additive-only, B-series).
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

	sb := newScopeBuilder(client, false)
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

// liveScopesCase runs scopeBuilder.List with no retry delay and returns the
// catalog and the captured logs.
func liveScopesCase(t *testing.T, client *catalogFake) (map[string]struct{}, *logCapture) {
	t.Helper()

	logs := &logCapture{LevelEnabler: zapcore.DebugLevel}
	ctx := ctxzap.ToContext(context.Background(), zap.New(logs))

	sb := newScopeBuilder(client, false)
	sb.liveScopesRetryDelay = 0
	rv, results, err := sb.List(ctx, nil, rs.SyncOpAttrs{})
	require.NoError(t, err, "a GET /v3/scopes failure must not fail the sync")
	require.NotNil(t, results)

	got := make(map[string]struct{}, len(rv))
	for _, r := range rv {
		got[r.Id.Resource] = struct{}{}
	}
	return got, logs
}

// requireFallbackCatalog asserts the catalog is exactly the static floor plus
// the scopes observed on teammates, with no live-only scope.
func requireFallbackCatalog(t *testing.T, got map[string]struct{}) {
	t.Helper()

	for scope := range SendGridScopes {
		require.Contains(t, got, string(scope))
	}
	require.Contains(t, got, "zz.offcatalog.parent.read")
	require.Contains(t, got, "zz.offcatalog.sub.read")
	require.NotContains(t, got, "zz.live.only.read")
	require.Len(t, got, len(SendGridScopes)+2)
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

// TestScopeBuilder_List_LiveScopesForbiddenFallsBack proves a 403 from
// GET /v3/scopes (a key without the scope-list permission) falls back to the
// static and observed catalog after one call, with a single Warn line since
// the operator can fix it.
func TestScopeBuilder_List_LiveScopesForbiddenFallsBack(t *testing.T) {
	client := newCatalogFake()
	client.scopesErr = status.Error(codes.PermissionDenied, "403 Forbidden")

	got, logs := liveScopesCase(t, client)

	requireFallbackCatalog(t, got)
	require.Equal(t, 1, client.scopesCalls, "a 403 is not retried")
	warns := logsAtLevel(logs, zapcore.WarnLevel)
	require.Len(t, warns, 1)
	require.Contains(t, warns[0].message, "lacks permission to list scopes")
}

// TestScopeBuilder_List_LiveScopesUnavailableFallsBack proves a persistent
// 5xx (Unavailable) is retried a bounded number of times, then falls back
// without failing the sync and without a Warn line. Returning Unavailable to
// the syncer would make it retry without limit.
func TestScopeBuilder_List_LiveScopesUnavailableFallsBack(t *testing.T) {
	for _, code := range []codes.Code{codes.Unavailable, codes.DeadlineExceeded} {
		client := newCatalogFake()
		client.scopesErr = status.Error(code, "500 Internal Server Error")

		got, logs := liveScopesCase(t, client)

		requireFallbackCatalog(t, got)
		require.Equal(t, liveScopesAttempts, client.scopesCalls, code.String())
		require.Empty(t, logsAtLevel(logs, zapcore.WarnLevel), "transient failures log at Debug only")
		require.NotEmpty(t, logsAtLevel(logs, zapcore.DebugLevel))
	}
}

// TestScopeBuilder_List_LiveScopesOtherErrorFallsBack proves a non-retryable
// error other than 403 falls back after one call, at Debug.
func TestScopeBuilder_List_LiveScopesOtherErrorFallsBack(t *testing.T) {
	client := newCatalogFake()
	client.scopesErr = errors.New("baton-sendgrid: decoding response")

	got, logs := liveScopesCase(t, client)

	requireFallbackCatalog(t, got)
	require.Equal(t, 1, client.scopesCalls)
	require.Empty(t, logsAtLevel(logs, zapcore.WarnLevel))
}

// TestScopeBuilder_List_LiveScopesRecoversAfterRetry proves a transient
// failure followed by success uses the live catalog.
func TestScopeBuilder_List_LiveScopesRecoversAfterRetry(t *testing.T) {
	client := newCatalogFake()
	client.scopesErrs = []error{status.Error(codes.Unavailable, "503 Service Unavailable")}

	got, logs := liveScopesCase(t, client)

	require.Equal(t, 2, client.scopesCalls)
	require.Contains(t, got, "zz.live.only.read")
	require.Empty(t, logsAtLevel(logs, zapcore.WarnLevel))
}

// TestScopeBuilder_List_LiveScopesEmptyFallsBack proves an empty
// GET /v3/scopes response leaves the static and observed catalog intact.
func TestScopeBuilder_List_LiveScopesEmptyFallsBack(t *testing.T) {
	client := newCatalogFake()
	client.scopes = []string{}

	got, logs := liveScopesCase(t, client)

	requireFallbackCatalog(t, got)
	require.Equal(t, 1, client.scopesCalls)
	require.Empty(t, logsAtLevel(logs, zapcore.WarnLevel))
}

// TestScopeBuilder_List_CanceledContextFails proves cancellation is not
// mistaken for a GET /v3/scopes failure to fall back from.
func TestScopeBuilder_List_CanceledContextFails(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := newCatalogFake()
	client.scopesErr = status.Error(codes.Canceled, "context canceled")

	rv, _, err := newScopeBuilder(client, false).List(ctx, nil, rs.SyncOpAttrs{})
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, rv)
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
	// scopesErrs fails successive GetScopes calls in order before falling
	// through to the embedded scopes/scopesErr.
	scopesErrs []error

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
	if len(f.scopesErrs) > 0 {
		err := f.scopesErrs[0]
		f.scopesErrs = f.scopesErrs[1:]
		return nil, err
	}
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

func listScopeCatalog(t *testing.T, sb *scopeBuilder) map[string]struct{} {
	t.Helper()

	rv, results, err := sb.List(context.Background(), nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.NotNil(t, results)
	require.Empty(t, results.NextPageToken)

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

	got := listScopeCatalog(t, newScopeBuilder(client, false))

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

	got := listScopeCatalog(t, newScopeBuilder(client, true))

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

	got := listScopeCatalog(t, newScopeBuilder(client, false))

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

		rv, _, err := newScopeBuilder(client, false).List(context.Background(), nil, rs.SyncOpAttrs{})
		require.Error(t, err, code.String())
		require.ErrorIs(t, err, client.detailErr, code.String())
		require.Empty(t, rv, code.String())
	}

	// A 403 on a sub-account teammate's read propagates too.
	readErr := status.Error(codes.PermissionDenied, "403 Forbidden")
	sub := &subuserReadErrFake{catalogFake: newCatalogFake(), err: readErr}
	_, _, err := newScopeBuilder(sub, false).List(context.Background(), nil, rs.SyncOpAttrs{})
	require.ErrorIs(t, err, readErr)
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

// TestScopeBuilder_List_TeammateRemovedSinceListingIsSkipped proves a teammate
// deleted between the listing and its read (404) contributes no scopes and
// does not fail the catalog.
func TestScopeBuilder_List_TeammateRemovedSinceListingIsSkipped(t *testing.T) {
	client := newCatalogFake()
	delete(client.teammateScopesBy, catalogKey("sub1", "local-1"))

	got := listScopeCatalog(t, newScopeBuilder(client, false))

	require.Contains(t, got, "zz.offcatalog.parent.read")
	require.NotContains(t, got, "zz.offcatalog.sub.read")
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

// TestScopeGrants_SubaccountScopesOutsideBothCatalogsResolve is the
// sync-level regression for off-catalog scopes: it runs the teammate List
// (parent and subuser flows) and Grants the way the syncer does, with the
// expected subuser_access 403 for the sub-account teammate, and proves every
// scope grant — including scopes absent from the static floor and
// GET /v3/scopes on both a parent admin and a sub-account teammate — points at
// a scope resource in the catalog, so it resolves to an "assigned"
// entitlement.
func TestScopeGrants_SubaccountScopesOutsideBothCatalogsResolve(t *testing.T) {
	ctx := context.Background()
	client := &subuserAccessForbiddenFake{catalogFake: newCatalogFake()}

	// Entitlement IDs exactly as the syncer stores them: scopeBuilder.List,
	// then scopeBuilder.Entitlements for each listed scope.
	sb := newScopeBuilder(client, false)
	scopes, _, err := sb.List(ctx, nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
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
