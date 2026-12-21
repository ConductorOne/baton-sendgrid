package connector

import (
	"context"
	"fmt"
	"slices"

	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"
	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	ent "github.com/conductorone/baton-sdk/pkg/types/entitlement"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type scopeBuilder struct {
	resourceType *v2.ResourceType
	client       SendGridClient
	// ignoreSubusers mirrors the subuser builder: when subusers are not
	// synced, their teammates are not emitted, so their scopes are not
	// collected for the catalog either.
	ignoreSubusers bool
}

const assignedEntitlement = "assigned"

func (r *scopeBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return scopeResourceType
}

// List emits the scope catalog: the static floor, the live GET /v3/scopes
// response, and every scope currently granted to a synced teammate. The last
// part gives each scope grant teammateBuilder.Grants emits a scope resource
// and an "assigned" entitlement, including scopes GET /v3/scopes omits (a live
// account reported billing.* on teammates but not in GET /v3/scopes).
func (r *scopeBuilder) List(ctx context.Context, _ *v2.ResourceId, _ rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	l := ctxzap.Extract(ctx)

	// A failed GET /v3/scopes fails the List with the request's gRPC code, so
	// the syncer retries transient errors instead of syncing a smaller catalog.
	live, err := r.client.GetScopes(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("baton-sendgrid: failed to list scopes: %w", err)
	}

	observed, err := r.observedScopes(ctx)
	if err != nil {
		return nil, nil, err
	}

	catalog := make(map[Scope]struct{}, len(SendGridScopes)+len(live))
	for scope := range SendGridScopes {
		catalog[scope] = struct{}{}
	}
	for _, scope := range live {
		// GET /v3/scopes also returns account/UI state flags; they are never
		// assignable, so they must not become scope entitlements.
		if isTeammateNonGrantScope(Scope(scope)) {
			continue
		}
		catalog[Scope(scope)] = struct{}{}
	}
	var offCatalog []string
	for scope := range observed {
		if isTeammateNonGrantScope(scope) {
			continue
		}
		if _, ok := catalog[scope]; ok {
			continue
		}
		catalog[scope] = struct{}{}
		offCatalog = append(offCatalog, string(scope))
	}
	if len(offCatalog) > 0 {
		slices.Sort(offCatalog)
		l.Debug("baton-sendgrid: adding teammate scopes absent from the static and live catalogs", zap.Strings("scopes", offCatalog))
	}

	keys := make([]Scope, 0, len(catalog))
	for scope := range catalog {
		keys = append(keys, scope)
	}
	slices.Sort(keys)

	rv := make([]*v2.Resource, 0, len(keys))
	for _, scope := range keys {
		rb, err := scopeResource(scope)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, rb)
	}
	return rv, &rs.SyncOpResults{}, nil
}

func (r *scopeBuilder) Entitlements(_ context.Context, resource *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	var rv []*v2.Entitlement
	assigmentOptions := []ent.EntitlementOption{
		ent.WithGrantableTo(teammateResourceType),
		ent.WithDescription(fmt.Sprintf("Assigned %s to scopes", teammateResourceType.DisplayName)),
		ent.WithDisplayName(fmt.Sprintf("%s scope %s", teammateResourceType.DisplayName, resource.DisplayName)),
	}
	rv = append(rv, ent.NewAssignmentEntitlement(resource, assignedEntitlement, assigmentOptions...))

	return rv, &rs.SyncOpResults{}, nil
}

// Grants returns empty — scope grants are emitted by teammateBuilder.Grants.
func (r *scopeBuilder) Grants(_ context.Context, _ *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
	return nil, &rs.SyncOpResults{}, nil
}

// observedScopes returns the set of scopes granted to every teammate the
// teammate builder emits: parent-scope teammates and, unless subusers are
// ignored, the sub-account-only teammates of each subuser (read with
// on-behalf-of). These are the GET requests teammateBuilder.List/Grants issue,
// so the http cache usually serves them once per sync.
func (r *scopeBuilder) observedScopes(ctx context.Context) (map[Scope]struct{}, error) {
	l := ctxzap.Extract(ctx)

	rv := make(map[Scope]struct{})
	addScopes := func(scopes []string) {
		for _, scope := range scopes {
			rv[Scope(scope)] = struct{}{}
		}
	}

	parentTeammates := make(map[string]struct{})
	err := forEachTeammate(ctx, r.client, "", func(tm *models.Teammate) error {
		parentTeammates[tm.Username] = struct{}{}
		scopes, err := r.teammateScopes(ctx, tm.Username, "")
		addScopes(scopes)
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to list teammates for scope catalog: %w", err)
	}

	if r.ignoreSubusers {
		return rv, nil
	}

	// A sub-account-only teammate is read under every subuser that lists it,
	// so the catalog does not depend on which subuser emits it. The teammate
	// builder reads it under only one of them, so a failed read is an error
	// only when no read of that teammate succeeded.
	read := make(map[string]struct{})
	var failed []string
	readErrs := make(map[string]error)

	token := &pagination.Token{}
	for {
		subusers, next, err := r.client.GetSubusers(ctx, token)
		if err != nil {
			return nil, fmt.Errorf("baton-sendgrid: failed to list subusers for scope catalog: %w", err)
		}

		for _, su := range subusers {
			obo := sgclient.OnBehalfOf(su.Username)
			err := forEachTeammate(ctx, r.client, obo, func(tm *models.Teammate) error {
				if _, ok := parentTeammates[tm.Username]; ok {
					return nil
				}
				scopes, err := r.teammateScopes(ctx, tm.Username, obo)
				if err != nil {
					if _, seen := readErrs[tm.Username]; !seen {
						failed = append(failed, tm.Username)
						readErrs[tm.Username] = err
					}
					l.Debug("baton-sendgrid: failed to read subuser teammate scopes", zap.String("subuser_username", su.Username), zap.String("username", tm.Username), zap.Error(err))
					return nil
				}
				read[tm.Username] = struct{}{}
				addScopes(scopes)
				return nil
			})
			if err != nil {
				// Same tolerance as teammateBuilder.listSubuserTeammates: a
				// subuser the key cannot list teammates for contributes none.
				if status.Code(err) == codes.PermissionDenied {
					l.Debug("baton-sendgrid: missing permission to list teammates for subuser, skipping its scopes", zap.String("subuser_username", su.Username), zap.Error(err))
					continue
				}
				return nil, fmt.Errorf("baton-sendgrid: failed to list teammates for subuser %s for scope catalog: %w", su.Username, err)
			}
		}

		if next == "" || len(subusers) == 0 {
			break
		}
		token = &pagination.Token{Token: next}
	}

	for _, username := range failed {
		if _, ok := read[username]; !ok {
			return nil, readErrs[username]
		}
	}
	return rv, nil
}

// teammateScopes returns the scopes SendGrid reports for a teammate. A
// teammate removed since it was listed has no grants, so NotFound yields no
// scopes rather than an error.
func (r *scopeBuilder) teammateScopes(ctx context.Context, username string, onBehalfOf sgclient.OnBehalfOf) ([]string, error) {
	tm, err := r.client.GetSpecificTeammate(ctx, sgclient.Username(username), onBehalfOf)
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, fmt.Errorf("baton-sendgrid: failed to get teammate %s: %w", username, err)
	}
	return tm.Scopes, nil
}

// forEachTeammate pages through GET /v3/teammates (scoped to a subuser when
// onBehalfOf is set) and calls fn for each teammate. Termination matches
// teammateBuilder.List: the client always returns a next offset, so an empty
// page ends the listing.
func forEachTeammate(ctx context.Context, client SendGridClient, onBehalfOf sgclient.OnBehalfOf, fn func(*models.Teammate) error) error {
	token := &pagination.Token{}
	for {
		teammates, next, err := client.GetTeammates(ctx, token, onBehalfOf)
		if err != nil {
			return err
		}

		for _, tm := range teammates {
			if err := fn(tm); err != nil {
				return err
			}
		}

		if next == "" || len(teammates) == 0 {
			return nil
		}
		token = &pagination.Token{Token: next}
	}
}

// ResourceProvisioner

func (r *scopeBuilder) Grant(ctx context.Context, principal *v2.Resource, entitlement *v2.Entitlement) ([]*v2.Grant, annotations.Annotations, error) {
	l := ctxzap.Extract(ctx)

	if principal.Id.ResourceType != teammateResourceType.Id {
		return nil, nil, fmt.Errorf("baton-sendgrid: principal resource type is not %s", teammateResourceType.Id)
	}

	scopeId := entitlement.Resource.Id.Resource
	principalUsername := principal.Id.Resource

	onBehalfOf, err := teammateOnBehalfOf(ctx, r.client, principal)
	if err != nil {
		return nil, nil, err
	}

	teammate, onBehalfOf, err := getTeammateWithFreshOnBehalfOf(ctx, r.client, principal, principalUsername, onBehalfOf)
	if err != nil {
		return nil, nil, err
	}

	index := slices.IndexFunc(teammate.Scopes, func(c string) bool {
		return c == scopeId
	})
	if index >= 0 {
		l.Info(
			"baton-sendgrid: scope already granted to teammate",
			zap.String("scope", scopeId),
			zap.String("teammate", principalUsername),
		)

		return []*v2.Grant{}, annotations.New(&v2.GrantAlreadyExists{}), nil
	}

	teammate.Scopes = append(teammate.Scopes, scopeId)

	err = r.client.SetTeammateScopes(ctx, sgclient.Username(principalUsername), teammate.Scopes, teammate.IsAdmin, sgclient.OnBehalfOf(onBehalfOf))
	if err != nil {
		return nil, nil, err
	}

	scopeRs, err := scopeResource(Scope(scopeId))
	if err != nil {
		return nil, nil, err
	}

	return []*v2.Grant{grant.NewGrant(scopeRs, assignedEntitlement, principal.Id)}, nil, nil
}

func (r *scopeBuilder) Revoke(ctx context.Context, g *v2.Grant) (annotations.Annotations, error) {
	l := ctxzap.Extract(ctx)

	principal := g.Principal
	scopeToRemove := g.Entitlement.Resource.Id.Resource
	principalUsername := principal.Id.Resource

	if principal.Id.ResourceType != teammateResourceType.Id {
		return nil, fmt.Errorf("baton-sendgrid: principal resource type is not %s", teammateResourceType.Id)
	}

	onBehalfOf, err := teammateOnBehalfOf(ctx, r.client, principal)
	if err != nil {
		return nil, err
	}

	teammate, onBehalfOf, err := getTeammateWithFreshOnBehalfOf(ctx, r.client, principal, principalUsername, onBehalfOf)
	if err != nil {
		return nil, err
	}

	index := slices.IndexFunc(teammate.Scopes, func(c string) bool {
		return c == scopeToRemove
	})
	if index < 0 {
		l.Info(
			"baton-sendgrid: scope not found in teammate",
			zap.String("scope", scopeToRemove),
			zap.String("teammate", principalUsername),
		)

		return annotations.New(&v2.GrantAlreadyRevoked{}), nil
	}

	teammate.Scopes = append(teammate.Scopes[:index], teammate.Scopes[index+1:]...)

	err = r.client.SetTeammateScopes(ctx, sgclient.Username(principalUsername), teammate.Scopes, teammate.IsAdmin, sgclient.OnBehalfOf(onBehalfOf))
	if err != nil {
		return nil, err
	}

	return nil, nil
}

func newScopeBuilder(c SendGridClient, ignoreSubusers bool) *scopeBuilder {
	return &scopeBuilder{
		resourceType:   scopeResourceType,
		client:         c,
		ignoreSubusers: ignoreSubusers,
	}
}
