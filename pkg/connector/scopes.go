package connector

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"
	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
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
}

const (
	assignedEntitlement = "assigned"

	// SendGrid assigns the scopes under this prefix only through admin status,
	// so they are not grantable on their own.
	// https://www.twilio.com/docs/sendgrid/ui/account-and-settings/teammate-permissions
	adminOnlyScopePrefix = "teammates."
)

func (r *scopeBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return scopeResourceType
}

// List emits the scope catalog in one page: the static floor and the live
// GET /v3/scopes response, sorted. With a teammate parent (teammateResource
// sets the ChildResourceType annotation) it emits the scopes that teammate
// holds outside the floor.
func (r *scopeBuilder) List(ctx context.Context, parentResourceID *v2.ResourceId, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	if parentResourceID != nil {
		if isUnexpectedTeammateParent(ctx, parentResourceID, scopeResourceType.Id) {
			return nil, nil, nil
		}
		return r.listTeammateScopes(ctx, parentResourceID.GetResource(), opts)
	}

	// A failed GET /v3/scopes fails the List with the request's gRPC code, so
	// the syncer retries transient errors instead of syncing a smaller catalog.
	live, err := r.client.GetScopes(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("baton-sendgrid: failed to list scopes: %w", err)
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

	rv := make([]*v2.Resource, 0, len(catalog))
	for _, scope := range sortedScopes(catalog) {
		rb, err := scopeResource(scope)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, rb)
	}
	return rv, &rs.SyncOpResults{}, nil
}

// listTeammateScopes returns a scope resource for each grantable scope outside
// the static floor that the teammate holds, read under the on-behalf-of
// teammateBuilder.Grants uses, so each scope it grants has an "assigned"
// entitlement even when GET /v3/scopes does not return it.
func (r *scopeBuilder) listTeammateScopes(ctx context.Context, username string, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	onBehalfOf, err := coveringSubuserUsername(ctx, r.client, opts, username)
	if err != nil {
		return nil, nil, err
	}

	tm, err := r.client.GetSpecificTeammate(ctx, sgclient.Username(username), sgclient.OnBehalfOf(onBehalfOf))
	if err != nil {
		// A teammate removed since it was listed holds no scopes.
		if status.Code(err) == codes.NotFound {
			return nil, &rs.SyncOpResults{}, nil
		}
		return nil, nil, fmt.Errorf("baton-sendgrid: failed to get scopes of teammate %s: %w", username, err)
	}

	held := make(map[Scope]struct{})
	for _, s := range tm.Scopes {
		scope := Scope(s)
		if _, ok := SendGridScopes[scope]; ok || isTeammateNonGrantScope(scope) {
			continue
		}
		held[scope] = struct{}{}
	}

	rv := make([]*v2.Resource, 0, len(held))
	for _, scope := range sortedScopes(held) {
		res, err := scopeResource(scope)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, res)
	}
	return rv, &rs.SyncOpResults{}, nil
}

func (r *scopeBuilder) Entitlements(_ context.Context, resource *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	var rv []*v2.Entitlement
	assigmentOptions := []ent.EntitlementOption{
		ent.WithDescription(fmt.Sprintf("Assigned %s to scopes", teammateResourceType.DisplayName)),
		ent.WithDisplayName(fmt.Sprintf("%s scope %s", teammateResourceType.DisplayName, resource.DisplayName)),
	}
	if !strings.HasPrefix(resource.GetId().GetResource(), adminOnlyScopePrefix) {
		assigmentOptions = append(assigmentOptions, ent.WithGrantableTo(teammateResourceType))
	}
	rv = append(rv, ent.NewAssignmentEntitlement(resource, assignedEntitlement, assigmentOptions...))

	return rv, &rs.SyncOpResults{}, nil
}

// Grants returns empty — scope grants are emitted by teammateBuilder.Grants.
func (r *scopeBuilder) Grants(_ context.Context, _ *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
	return nil, &rs.SyncOpResults{}, nil
}

func sortedScopes(set map[Scope]struct{}) []Scope {
	return slices.Sorted(maps.Keys(set))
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

	// Observed: SendGrid answers the PATCH with a 2xx while dropping a scope it
	// does not assign to this teammate (teammates.* on a non-admin), so only a
	// read after the write confirms it.
	updated, err := r.teammateAfterWrite(ctx, principalUsername, onBehalfOf, "granting", scopeId)
	if err != nil {
		return nil, nil, err
	}
	if !slices.Contains(updated.Scopes, scopeId) {
		return nil, nil, status.Errorf(
			codes.FailedPrecondition,
			"baton-sendgrid: SendGrid accepted the request but did not assign scope %s to teammate %s",
			scopeId,
			principalUsername,
		)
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
		// Observed: SendGrid answers 400 when a scope is removed from an admin.
		if teammate.IsAdmin && status.Code(err) == codes.InvalidArgument {
			return nil, fmt.Errorf(
				"baton-sendgrid: SendGrid rejected removing scope %s from teammate %s: admins hold every scope, so remove the teammate's admin status first: %w",
				scopeToRemove,
				principalUsername,
				err,
			)
		}
		return nil, err
	}

	updated, err := r.teammateAfterWrite(ctx, principalUsername, onBehalfOf, "revoking", scopeToRemove)
	if err != nil {
		// A teammate deleted since the write holds no scope.
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		return nil, err
	}
	if slices.Contains(updated.Scopes, scopeToRemove) {
		// Twilio documents that admins hold every scope:
		// https://www.twilio.com/docs/sendgrid/ui/account-and-settings/teammate-permissions
		if updated.IsAdmin {
			return nil, status.Errorf(
				codes.FailedPrecondition,
				"baton-sendgrid: SendGrid did not remove scope %s from teammate %s: admins hold every scope, so remove the teammate's admin status first",
				scopeToRemove,
				principalUsername,
			)
		}
		return nil, status.Errorf(
			codes.FailedPrecondition,
			"baton-sendgrid: SendGrid accepted the request but did not remove scope %s from teammate %s",
			scopeToRemove,
			principalUsername,
		)
	}

	return nil, nil
}

// teammateAfterWrite reads the teammate past the HTTP cache under the
// on-behalf-of the write used, since a 2xx on the PATCH does not show which
// scopes SendGrid stored.
func (r *scopeBuilder) teammateAfterWrite(ctx context.Context, username, onBehalfOf, action, scope string) (*models.TeammateScope, error) {
	tm, err := r.client.GetSpecificTeammateNoCache(ctx, sgclient.Username(username), sgclient.OnBehalfOf(onBehalfOf))
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to read scopes of teammate %s after %s %s: %w", username, action, scope, err)
	}
	return tm, nil
}

func newScopeBuilder(c SendGridClient) *scopeBuilder {
	return &scopeBuilder{
		resourceType: scopeResourceType,
		client:       c,
	}
}
