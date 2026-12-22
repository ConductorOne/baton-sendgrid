package connector

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newOffCatalogSendGrid serves a parent-scope teammate and a sub-account
// teammate (listed under subuser s1 next to the parent one), each holding a
// scope that neither the static floor nor GET /v3/scopes contains.
func newOffCatalogSendGrid() *fakeSendGrid {
	return &fakeSendGrid{
		scopes:       []string{"mail.send"},
		parent:       []string{"p1"},
		subusers:     []string{"s1"},
		subTeammates: map[string][]string{"s1": {"p1", "a1"}},
		teammateScopes: map[string][]string{
			"/p1":   {"mail.send", "zz.parent.only.read"},
			"s1/a1": {"mail.send", "zz.sub.only.read", "ui.provision"},
		},
	}
}

// TestSync_TeammateListScopesGetEntitlements pins the SDK behaviour the scope
// catalog relies on: the syncer stores every resource a List returns whatever
// its type, and plans entitlements from all stored resources, so a scope the
// teammate List returns gets its "assigned" entitlement and its grant
// resolves. It holds with one and four workers, whichever List ends first.
func TestSync_TeammateListScopesGetEntitlements(t *testing.T) {
	for _, workers := range []int{1, 4} {
		for _, slow := range []string{"", "GET /v3/scopes", "GET /v3/teammates"} {
			for _, syncTypes := range [][]string{nil, {teammateResourceType.Id, scopeResourceType.Id, subuserResourceType.Id}} {
				name := fmt.Sprintf("workers=%d slow=%q types=%v", workers, slow, syncTypes)
				api := newOffCatalogSendGrid()
				if slow != "" {
					api.delay = map[string]time.Duration{slow: 100 * time.Millisecond}
				}

				res := realSync(t, api, workers, syncTypes)
				require.NoError(t, res.err, name)

				require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id), name)
				for _, c := range []struct{ scope, teammate string }{
					{"zz.parent.only.read", "p1"},
					{"zz.sub.only.read", "a1"},
				} {
					require.Contains(t, res.resourceIDs(scopeResourceType.Id), c.scope, name)
					require.True(t, res.entitlements["scope:"+c.scope+":"+assignedEntitlement], name)
					require.NotNil(t, res.scopeGrant(c.scope, c.teammate), name)
				}
				require.NotContains(t, res.resourceIDs(scopeResourceType.Id), "ui.provision", name)
				require.Empty(t, res.danglingGrants(), name)
			}
		}
	}
}

// TestSync_TransientParentCheckFailureLosesNoTeammate proves a 503 on the
// parent-scope check of a subuser's second teammate makes the syncer retry
// the page and both sub-account teammates, with their scope grants, are
// stored.
func TestSync_TransientParentCheckFailureLosesNoTeammate(t *testing.T) {
	api := newOffCatalogSendGrid()
	api.subTeammates["s1"] = []string{"a1", "p1", "a2"}
	api.teammateScopes["s1/a2"] = []string{"zz.sub.a2.read"}
	failed := false
	api.hook = func(line string) (int, http.Header) {
		if line == "GET /v3/teammates/a2" && !failed {
			failed = true
			return http.StatusServiceUnavailable, nil
		}
		return 0, nil
	}

	res := realSync(t, api, 1, nil)
	require.NoError(t, res.err)
	require.True(t, failed)
	require.ElementsMatch(t, []string{"p1", "a1", "a2"}, res.resourceIDs(teammateResourceType.Id))
	require.NotNil(t, res.scopeGrant("zz.sub.only.read", "a1"))
	require.NotNil(t, res.scopeGrant("zz.sub.a2.read", "a2"))
	require.Empty(t, res.danglingGrants())
}

// TestSync_TeammateListingsPageBy50 proves every teammate is synced when the
// parent and subuser listings span several 50-teammate pages, and counts the
// list requests: one per page plus the empty page that ends each listing.
func TestSync_TeammateListingsPageBy50(t *testing.T) {
	api := newOffCatalogSendGrid()
	var want []string
	for i := range 120 {
		u := fmt.Sprintf("p%03d", i)
		api.parent = append(api.parent, u)
		api.teammateScopes["/"+u] = []string{"mail.send"}
		want = append(want, u)
	}
	for i := range 60 {
		u := fmt.Sprintf("a%03d", i)
		api.subTeammates["s1"] = append(api.subTeammates["s1"], u)
		api.teammateScopes["s1/"+u] = []string{fmt.Sprintf("zz.sub.%03d.read", i)}
		want = append(want, u)
	}
	want = append(want, "p1", "a1")

	res := realSync(t, api, 1, nil)
	require.NoError(t, res.err)
	require.ElementsMatch(t, want, res.resourceIDs(teammateResourceType.Id))
	require.NotNil(t, res.scopeGrant("zz.sub.059.read", "a059"))
	require.Empty(t, res.danglingGrants())
	require.Equal(t, 4, api.requestCount("GET /v3/teammates"), "121 parent teammates: 3 pages and an empty one")
	require.Equal(t, 3, api.requestCount("GET /v3/teammates obo=s1"), "62 subuser teammates: 2 pages and an empty one")
}

// TestSync_ResourceTypeFilter proves the filter wiring through
// NewLambdaConnector: with scope excluded the teammate List and Grants read no
// teammate's scopes and no scope resource is stored; with teammate excluded
// the only request is GET /v3/scopes.
func TestSync_ResourceTypeFilter(t *testing.T) {
	newAPI := func() *fakeSendGrid {
		api := newOffCatalogSendGrid()
		api.subTeammates["s1"] = []string{"a1"}
		return api
	}

	api := newAPI()
	res := realSync(t, api, 1, []string{teammateResourceType.Id, subuserResourceType.Id, teammateInvitationResourceType.Id})
	require.NoError(t, res.err)
	require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id))
	require.Empty(t, res.resources[scopeResourceType.Id])
	require.Zero(t, api.requestCount("GET /v3/scopes"))
	require.Zero(t, api.requestCount("GET /v3/teammates/p1"), "the parent-scope teammate's scopes are not read")
	require.Zero(t, api.requestCount("GET /v3/teammates/a1 obo=s1"), "the sub-account teammate's scopes are not read")
	require.Equal(t, 1, api.requestCount("GET /v3/teammates/a1"), "the parent-scope check is still made")

	// Control: with scope synced, the same reads are made.
	api = newAPI()
	res = realSync(t, api, 1, []string{teammateResourceType.Id, subuserResourceType.Id, teammateInvitationResourceType.Id, scopeResourceType.Id})
	require.NoError(t, res.err)
	require.Equal(t, 1, api.requestCount("GET /v3/teammates/p1"))
	require.Equal(t, 1, api.requestCount("GET /v3/teammates/a1 obo=s1"))

	api = newAPI()
	res = realSync(t, api, 1, []string{scopeResourceType.Id})
	require.NoError(t, res.err)
	require.Equal(t, []string{"GET /v3/scopes"}, api.requests)
	require.Len(t, res.resources[scopeResourceType.Id], len(SendGridScopes))
}

// TestSync_TransientScopeReadFailureLosesNothing proves a 503 on a teammate's
// scope read fails that teammate List page, and the page the syncer retries
// stores every teammate and scope grant.
func TestSync_TransientScopeReadFailureLosesNothing(t *testing.T) {
	for _, line := range []string{"GET /v3/teammates/p1", "GET /v3/teammates/a1 obo=s1"} {
		api := newOffCatalogSendGrid()
		failed := false
		api.hook = func(l string) (int, http.Header) {
			if l == line && !failed {
				failed = true
				return http.StatusServiceUnavailable, nil
			}
			return 0, nil
		}

		res := realSync(t, api, 1, nil)
		require.NoError(t, res.err, line)
		require.True(t, failed, line)
		require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id), line)
		require.NotNil(t, res.scopeGrant("zz.parent.only.read", "p1"), line)
		require.NotNil(t, res.scopeGrant("zz.sub.only.read", "a1"), line)
		require.Empty(t, res.danglingGrants(), line)
	}
}

// TestSync_SubuserDeletedAfterListingCompletes proves the sync completes when
// a subuser is deleted after it was listed and SendGrid answers 404 for its
// teammates: the syncer records the parented List's NotFound as a warning.
func TestSync_SubuserDeletedAfterListingCompletes(t *testing.T) {
	api := newOffCatalogSendGrid()
	api.subusers = append(api.subusers, "s2")
	api.hook = func(line string) (int, http.Header) {
		if line == "GET /v3/teammates obo=s2" {
			return http.StatusNotFound, nil
		}
		return 0, nil
	}

	res := realSync(t, api, 1, nil)
	require.NoError(t, res.err)
	require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id))
	require.NotNil(t, res.scopeGrant("zz.sub.only.read", "a1"))
	require.Empty(t, res.danglingGrants())
}

// TestSync_TeammateUnderTwoSubusersHasNoDanglingGrant proves a teammate listed
// under two subusers that report different scopes for it gets an entitlement
// for every scope grant with four workers, whichever subuser emits it: the
// teammate List and Grants read its scopes under the same subuser.
func TestSync_TeammateUnderTwoSubusersHasNoDanglingGrant(t *testing.T) {
	api := newOffCatalogSendGrid()
	api.subusers = append(api.subusers, "s2")
	api.subTeammates["s2"] = []string{"a1"}
	api.teammateScopes["s2/a1"] = []string{"zz.sub.s2.read"}
	api.delay = map[string]time.Duration{"GET /v3/teammates obo=s1": 5 * time.Millisecond}

	res := realSync(t, api, 4, nil)
	require.NoError(t, res.err)
	require.Contains(t, res.resourceIDs(teammateResourceType.Id), "a1")
	require.Empty(t, res.danglingGrants())
}
