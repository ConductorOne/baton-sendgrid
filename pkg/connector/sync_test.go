package connector

import (
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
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

// TestSync_TeammateChildScopesGetEntitlements proves a scope outside the floor
// and GET /v3/scopes, held by a parent-scope or a sub-account teammate, is
// stored by the scope List under that teammate with its "assigned"
// entitlement, and its grant resolves, with one and four workers, whichever
// List ends first, and with every SDK ingest invariant failing the sync.
func TestSync_TeammateChildScopesGetEntitlements(t *testing.T) {
	for _, workers := range []int{1, 4} {
		for _, slow := range []string{"", "GET /v3/scopes", "GET /v3/teammates"} {
			for _, syncTypes := range [][]string{nil, {teammateResourceType.Id, scopeResourceType.Id, subuserResourceType.Id}} {
				name := fmt.Sprintf("workers=%d slow=%q types=%v", workers, slow, syncTypes)
				api := newOffCatalogSendGrid()
				if slow != "" {
					api.delay = map[string]time.Duration{slow: 100 * time.Millisecond}
				}

				res := realSyncWith(t, api, syncOpts{workers: workers, connectorTypes: syncTypes, syncerTypes: syncTypes, failFast: true})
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

// TestSync_ResourceTypeFilter proves the filter wiring through
// NewLambdaConnector: with scope excluded no List or Grants reads a teammate's
// scopes and no scope resource is stored; with teammate excluded the only
// request is GET /v3/scopes.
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
// scope read fails the scope List under that teammate, and the List the syncer
// retries stores every teammate and scope grant.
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
// for every scope grant with four workers when the two subusers' checks do not
// overlap, as the delay on s1 ensures: the scope List under the teammate and
// Grants read its scopes under the subuser that emits it.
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

// TestSync_SyncerOnlyFilterExcludingScopeCompletes proves a sync whose syncer
// excludes scope while the connector's options do not, as when the selection
// reaches only the syncer, completes with every teammate and no scope
// resource or grant: the syncer schedules no scope List under the teammates.
func TestSync_SyncerOnlyFilterExcludingScopeCompletes(t *testing.T) {
	for _, workers := range []int{1, 4} {
		api := newOffCatalogSendGrid()
		res := realSyncWith(t, api, syncOpts{
			workers:     workers,
			syncerTypes: []string{teammateResourceType.Id, teammateInvitationResourceType.Id, subuserResourceType.Id},
			failFast:    true,
		})
		require.NoError(t, res.err, workers)
		require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id), workers)
		require.Empty(t, res.resources[scopeResourceType.Id], workers)
		require.Nil(t, res.scopeGrant("zz.parent.only.read", "p1"), workers)
		require.Empty(t, res.danglingGrants(), workers)
	}
}

// TestSync_ScopeHeldByManyTeammatesIsStoredOnce proves a scope that several
// parent-scope and sub-account teammates hold, one of them also in
// GET /v3/scopes, is stored once, identical to the root List's resource and
// with no parent, and each holder's grant resolves.
func TestSync_ScopeHeldByManyTeammatesIsStoredOnce(t *testing.T) {
	shared := []string{"mail.send", "zz.shared.read", "zz.live.shared.read"}
	for _, workers := range []int{1, 4} {
		api := &fakeSendGrid{
			scopes:       []string{"mail.send", "zz.live.shared.read"},
			parent:       []string{"p1", "p2", "p3"},
			subusers:     []string{"s1", "s2"},
			subTeammates: map[string][]string{"s1": {"a1", "a2", "p1"}, "s2": {"a3", "p2"}},
			teammateScopes: map[string][]string{
				"/p1": shared, "/p2": shared, "/p3": shared,
				"s1/a1": shared, "s1/a2": shared, "s2/a3": shared,
			},
		}
		res := realSyncWith(t, api, syncOpts{workers: workers, failFast: true})
		require.NoError(t, res.err, workers)
		for _, scope := range []string{"zz.shared.read", "zz.live.shared.read"} {
			want, err := scopeResource(Scope(scope))
			require.NoError(t, err)
			var stored []*v2.Resource
			for _, r := range res.resources[scopeResourceType.Id] {
				if r.GetId().GetResource() == scope {
					stored = append(stored, r)
				}
			}
			require.Len(t, stored, 1, scope)
			require.True(t, proto.Equal(want, stored[0]), scope)
			for _, tm := range []string{"p1", "p2", "p3", "a1", "a2", "a3"} {
				require.NotNil(t, res.scopeGrant(scope, tm), scope+" "+tm)
			}
		}
		require.Empty(t, res.danglingGrants(), workers)
	}
}

var teammateDetailRead = regexp.MustCompile(`^GET /v3/teammates/[^/ ]+( obo=\S+)?$`)

// TestSync_RateLimitedTeammateReadsLoseNothing answers 429, with SendGrid's
// rate-limit headers, to teammate reads above 12 per second, and proves every
// teammate and its scope grant is stored once the syncer has waited and
// retried.
func TestSync_RateLimitedTeammateReadsLoseNothing(t *testing.T) {
	api := &fakeSendGrid{
		scopes:         []string{"mail.send"},
		subusers:       []string{"s1", "s2"},
		subTeammates:   map[string][]string{},
		teammateScopes: map[string][]string{},
	}
	held := map[string]string{}
	for i := range 20 {
		u := fmt.Sprintf("p%02d", i)
		api.parent = append(api.parent, u)
		api.teammateScopes["/"+u] = []string{"mail.send", "zz." + u + ".read"}
		s := []string{"s1", "s2"}[i/10]
		api.subTeammates[s] = append(api.subTeammates[s], u)
		held[u] = "zz." + u + ".read"
	}
	for i := range 10 {
		u := fmt.Sprintf("a%02d", i)
		s := []string{"s1", "s2"}[i/5]
		api.subTeammates[s] = append([]string{u}, api.subTeammates[s]...)
		api.teammateScopes[s+"/"+u] = []string{"mail.send", "zz." + u + ".read"}
		held[u] = "zz." + u + ".read"
	}
	var window int64
	count, limited := 0, 0
	api.hook = func(line string) (int, http.Header) {
		if !teammateDetailRead.MatchString(line) {
			return 0, nil
		}
		now := time.Now().Unix()
		if now != window {
			window, count = now, 0
		}
		if count++; count <= 12 {
			return 0, nil
		}
		limited++
		return http.StatusTooManyRequests, http.Header{
			"X-Ratelimit-Limit":     {"12"},
			"X-Ratelimit-Remaining": {"0"},
			"X-Ratelimit-Reset":     {strconv.FormatInt(now+1, 10)},
		}
	}

	res := realSync(t, api, 1, nil)
	require.NoError(t, res.err)
	require.NotZero(t, limited)
	require.Len(t, res.resourceIDs(teammateResourceType.Id), len(held))
	for tm, scope := range held {
		require.NotNil(t, res.scopeGrant(scope, tm), tm)
		require.True(t, res.entitlements["scope:"+scope+":"+assignedEntitlement], tm)
	}
	require.Empty(t, res.danglingGrants())
}

// TestSync_AdminTeammatesScopeGrantResolves proves a teammates.* scope an
// admin holds is still stored with its "assigned" entitlement and a resolved
// grant, even though the entitlement is no longer grantable.
func TestSync_AdminTeammatesScopeGrantResolves(t *testing.T) {
	api := newOffCatalogSendGrid()
	api.scopes = append(api.scopes, "teammates.read")
	api.teammateScopes["/p1"] = append(api.teammateScopes["/p1"], "teammates.read", "teammates.update")

	res := realSyncWith(t, api, syncOpts{failFast: true})
	require.NoError(t, res.err)
	for _, scope := range []string{"teammates.read", "teammates.update"} {
		require.Contains(t, res.resourceIDs(scopeResourceType.Id), scope)
		require.True(t, res.entitlements["scope:"+scope+":"+assignedEntitlement], scope)
		require.NotNil(t, res.scopeGrant(scope, "p1"), scope)
	}
	require.Empty(t, res.danglingGrants())
}

// TestSync_ResumedBetweenTeammateAndScopeLists cancels a sync at the scope
// List under a parent-scope and under a sub-account teammate, resumes it from
// the same c1z, and proves the resumed sync reads the sub-account teammate on
// behalf of its subuser from the stored coverage and stores every scope grant.
func TestSync_ResumedBetweenTeammateAndScopeLists(t *testing.T) {
	for _, line := range []string{"GET /v3/teammates/p1", "GET /v3/teammates/a1 obo=s1"} {
		api := newOffCatalogSendGrid()
		api.subTeammates["s1"] = []string{"a1"}
		path := filepath.Join(t.TempDir(), "sync.c1z")
		interrupted := false
		first := realSyncWith(t, api, syncOpts{path: path, interrupt: func(l string) bool {
			if !interrupted && l == line {
				interrupted = true
				return true
			}
			return false
		}})
		require.True(t, interrupted, line)
		require.Error(t, first.err, line)
		subuserListings := api.requestCount("GET /v3/teammates obo=s1")

		res := realSyncWith(t, api, syncOpts{path: path, failFast: true})
		require.NoError(t, res.err, line)
		require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id), line)
		require.NotNil(t, res.scopeGrant("zz.parent.only.read", "p1"), line)
		require.NotNil(t, res.scopeGrant("zz.sub.only.read", "a1"), line)
		require.True(t, res.entitlements["scope:zz.sub.only.read:"+assignedEntitlement], line)
		require.Empty(t, res.danglingGrants(), line)
		if subuserListings == 1 {
			require.Equal(t, 1, api.requestCount("GET /v3/teammates obo=s1"), "%s: the resumed sync does not list s1's teammates again", line)
		}
	}
}

// TestSync_ResumedSyncIgnoresOlderCoverageKey resumes a sync whose session
// holds the "1" an older build stored for every covered teammate, on an
// account with no subuser 1, and proves it completes with every scope grant.
func TestSync_ResumedSyncIgnoresOlderCoverageKey(t *testing.T) {
	api := newOffCatalogSendGrid()
	api.subuserIDBase = 1000
	path := filepath.Join(t.TempDir(), "sync.c1z")
	interrupted := false
	first := realSyncWith(t, api, syncOpts{path: path, interrupt: func(l string) bool {
		if !interrupted && l == "GET /v3/teammates" {
			interrupted = true
			return true
		}
		return false
	}})
	require.True(t, interrupted)
	require.Error(t, first.err)

	res := realSyncWith(t, api, syncOpts{path: path, failFast: true, seed: map[string]string{"teammate_covered:p1": "1", "teammate_covered:a1": "1"}})
	require.NoError(t, res.err)
	require.ElementsMatch(t, []string{"p1", "a1"}, res.resourceIDs(teammateResourceType.Id))
	require.NotNil(t, res.scopeGrant("zz.parent.only.read", "p1"))
	require.NotNil(t, res.scopeGrant("zz.sub.only.read", "a1"))
	require.Empty(t, res.danglingGrants())
}
