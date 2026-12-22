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
	client := &scopeStateFake{
		scopes: []string{"mail.send", "sso.settings.read", "alerts.read"}, // alerts.read is in the floor too
	}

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
	client := &scopeStateFake{
		scopes: append([]string{"mail.send", "sso.settings.read"}, flags...),
	}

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
// List, the teammate List (parent and subuser) and Grants as the syncer does,
// with the expected subuser_access 403, and proves every scope grant resolves
// to an "assigned" entitlement, including scopes absent from the floor and
// GET /v3/scopes, which only the teammate List returns.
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
