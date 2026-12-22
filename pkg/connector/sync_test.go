package connector

import (
	"fmt"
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
