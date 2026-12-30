package connector

import (
	"context"
	"fmt"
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

const (
	accessEntitlement = "access"

	subuserUsernameSessionKeyPrefix = "teammate_subuser_username:"
	// A teammate's coverage is the ID of the subuser it is emitted under, or
	// teammateCoveredAtParent for a parent-scope teammate; the scope List reads
	// the teammate under the same subuser. The key is not "teammate_covered:",
	// where older builds store "1" for every teammate.
	teammateCoveredSessionKeyPrefix = "teammate_coverage:"
	teammateCoveredAtParent         = "parent"
)

type teammateBuilder struct {
	client SendGridClient
	// skipScopeResourceType reports whether scope is excluded from the sync
	// filter. Only the scope emission below is gated: teammates have their own
	// entitlements and subuser grants, so the resource-type-level skip
	// annotations would suppress real data and are deliberately not used here.
	skipScopeResourceType bool
}

func (u *teammateBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return teammateResourceType
}

// List has two flows, driven by whether the SDK calls it with a parent
// resource (subuserResource sets the ChildResourceType annotation, so the
// SDK calls List() once per synced subuser with that subuser as parent, in
// addition to the normal unparented call for the resource type):
//
//   - No parent: the parent-scope (global) teammates, unchanged. Every
//     teammate returned here has no ParentResourceId.
//   - Parent is a subuser: lists that subuser's teammates via the
//     on-behalf-of header (a mix of global admins and sub-account-local
//     teammates), and only emits the ones that don't also exist at parent
//     scope — otherwise a global admin would be re-emitted under every
//     subuser they can reach, flipping their ParentResourceId depending on
//     scan order. A teammate restricted to a group of Subusers (SendGrid's
//     subuser_access can list more than one) has the same problem without
//     parent-scope access, so emission is also deduped against teammates
//     already emitted under an earlier subuser in this sync.
func (u *teammateBuilder) List(ctx context.Context, parentResourceID *v2.ResourceId, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	if parentResourceID == nil {
		return u.listRootTeammates(ctx, opts)
	}

	return u.listSubuserTeammates(ctx, parentResourceID, opts)
}

func (u *teammateBuilder) listRootTeammates(ctx context.Context, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	teammates, pNextToken, err := u.client.GetTeammates(ctx, &opts.PageToken, "")
	if err != nil {
		return nil, nil, fmt.Errorf("baton-sendgrid: failed to list teammates: %w", err)
	}

	rv := make([]*v2.Resource, 0, len(teammates))
	for _, tm := range teammates {
		res, err := teammateResource(tm, nil, "")
		if err != nil {
			return nil, nil, err
		}

		rv = append(rv, res)
	}

	nextToken := ""
	if len(teammates) != 0 {
		nextToken = pNextToken
	}

	return rv, &rs.SyncOpResults{NextPageToken: nextToken}, nil
}

func (u *teammateBuilder) listSubuserTeammates(ctx context.Context, parentResourceID *v2.ResourceId, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	l := ctxzap.Extract(ctx)
	subuserID := parentResourceID.GetResource()

	subuserUsername, err := getSubuserUsername(ctx, u.client, opts, subuserID)
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			l.Debug("baton-sendgrid: missing permission to resolve subuser, skipping its teammates", zap.String("subuser_id", subuserID), zap.Error(err))
			return nil, &rs.SyncOpResults{NextPageToken: ""}, nil
		}
		return nil, nil, err
	}

	teammates, pNextToken, err := u.client.GetTeammates(ctx, &opts.PageToken, sgclient.OnBehalfOf(subuserUsername))
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			l.Debug("baton-sendgrid: missing permission to list teammates for subuser, skipping", zap.String("subuser_username", subuserUsername), zap.Error(err))
			return nil, &rs.SyncOpResults{NextPageToken: ""}, nil
		}
		return nil, nil, fmt.Errorf("baton-sendgrid: failed to list teammates for subuser %s: %w", subuserUsername, err)
	}

	var rv []*v2.Resource
	for _, tm := range teammates {
		shouldEmit, err := u.shouldEmitTeammate(ctx, opts, tm.Username, subuserID)
		if err != nil {
			return nil, nil, err
		}
		if !shouldEmit {
			continue
		}

		res, err := teammateResource(tm, parentResourceID, subuserUsername)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, res)
	}

	nextToken := ""
	if len(teammates) != 0 {
		nextToken = pNextToken
	}

	return rv, &rs.SyncOpResults{NextPageToken: nextToken}, nil
}

// getSubuserUsername resolves a subuser's username from its numeric ID.
func getSubuserUsername(ctx context.Context, client SendGridClient, opts rs.SyncOpAttrs, subuserID string) (string, error) {
	key := subuserUsernameSessionKeyPrefix + subuserID
	if opts.Session != nil {
		if raw, found, err := opts.Session.Get(ctx, key); err == nil && found {
			return string(raw), nil
		}
	}

	// Last-resort fallback: subuserBuilder.List (subuser.go) writes every
	// subuser's id->username mapping into the session as it syncs, and the
	// SDK always yields a subuser from its parent List() before calling this
	// connector's child List() for that subuser — so the cache lookup above
	// should always hit in practice. This scan-based call only runs if that
	// invariant is ever violated (e.g. no session configured).
	username, err := client.GetSubuserUsernameByID(ctx, subuserID)
	if err != nil {
		return "", err
	}

	if opts.Session != nil {
		_ = opts.Session.Set(ctx, key, []byte(username))
	}

	return username, nil
}

// coveringSubuserUsername returns the on-behalf-of a teammate was emitted
// under: the username of the subuser shouldEmitTeammate recorded, or "" for a
// parent-scope teammate. A teammate with no record is parent-scope, since the
// root List records nothing and a sub-account teammate is recorded before it
// is emitted.
func coveringSubuserUsername(ctx context.Context, client SendGridClient, opts rs.SyncOpAttrs, username string) (string, error) {
	if opts.Session == nil {
		return "", nil
	}
	raw, found, err := opts.Session.Get(ctx, teammateCoveredSessionKeyPrefix+username)
	if err != nil {
		return "", fmt.Errorf("baton-sendgrid: failed to read teammate coverage for %s: %w", username, err)
	}
	if !found || string(raw) == teammateCoveredAtParent {
		return "", nil
	}
	return getSubuserUsername(ctx, client, opts, string(raw))
}

// shouldEmitTeammate decides whether a teammate discovered under a subuser
// (via on-behalf-of) should be emitted as a resource for that subuser. It is
// false when the teammate is already covered elsewhere in this sync: either
// because it exists at parent scope (a global admin, visible under every
// subuser), or because it was already emitted under an earlier subuser (a
// teammate whose subuser_access spans a group of Subusers rather than a
// single one).
func (u *teammateBuilder) shouldEmitTeammate(ctx context.Context, opts rs.SyncOpAttrs, username string, subuserID string) (bool, error) {
	// The recorded coverage is the decision itself, so a retried or resumed
	// page emits the same teammates without checking them again.
	key := teammateCoveredSessionKeyPrefix + username
	if opts.Session != nil {
		raw, found, err := opts.Session.Get(ctx, key)
		if err != nil {
			return false, fmt.Errorf("baton-sendgrid: failed to read teammate coverage for %s: %w", username, err)
		}
		if found {
			return string(raw) == subuserID, nil
		}
	}

	existsAtParent, err := u.isParentScopeTeammate(ctx, username)
	if err != nil {
		return false, err
	}

	// With parallel workers two subusers can both reach this point for the
	// same teammate and both emit it; if its scopes differ per subuser, a
	// scope grant can lack its entitlement for that sync.
	if opts.Session != nil {
		coverage := subuserID
		if existsAtParent {
			coverage = teammateCoveredAtParent
		}
		if err := opts.Session.Set(ctx, key, []byte(coverage)); err != nil {
			return false, fmt.Errorf("baton-sendgrid: failed to record teammate coverage for %s: %w", username, err)
		}
	}

	return !existsAtParent, nil
}

// isParentScopeTeammate reports whether username exists as a parent-scope
// (global) teammate by checking the SendGrid API directly (no on-behalf-of).
func (u *teammateBuilder) isParentScopeTeammate(ctx context.Context, username string) (bool, error) {
	tm, err := u.client.GetSpecificTeammate(ctx, sgclient.Username(username), "")
	if err != nil && status.Code(err) != codes.NotFound {
		return false, fmt.Errorf("baton-sendgrid: failed to check parent-scope teammate %s: %w", username, err)
	}

	return tm != nil && tm.Username == username, nil
}

func (u *teammateBuilder) Entitlements(_ context.Context, resource *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	var rv []*v2.Entitlement
	assigmentOptions := []ent.EntitlementOption{
		ent.WithGrantableTo(subuserResourceType),
		ent.WithDescription(fmt.Sprintf("Teammate acess to %s", subuserResourceType.DisplayName)),
		ent.WithDisplayName(fmt.Sprintf("%s can access %s", resource.DisplayName, subuserResourceType.DisplayName)),
	}
	rv = append(rv, ent.NewAssignmentEntitlement(resource, accessEntitlement, assigmentOptions...))

	return rv, &rs.SyncOpResults{}, nil
}

func (u *teammateBuilder) Grants(ctx context.Context, resource *v2.Resource, opts rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
	var rv []*v2.Grant

	username := resource.Id.Resource

	onBehalfOf, err := teammateOnBehalfOf(ctx, u.client, resource)
	if err != nil {
		return nil, nil, err
	}

	logger := ctxzap.Extract(ctx)

	// Subuser access grants. SendGrid returns 403 here for a teammate that
	// only exists inside a subuser, by design, so treat it as "no access to
	// report" rather than a fatal error.
	access, nextToken, err := u.client.GetTeammatesSubAccess(ctx, sgclient.Username(username), &opts.PageToken, sgclient.OnBehalfOf(onBehalfOf))
	if err != nil {
		if status.Code(err) == codes.PermissionDenied {
			logger.Debug("baton-sendgrid: subuser_access forbidden for subuser-scoped teammate, skipping", zap.String("username", username), zap.Error(err))
			access, nextToken = nil, ""
		} else {
			return nil, nil, fmt.Errorf("baton-sendgrid: failed to get teammate subuser access for %s: %w", username, err)
		}
	}

	for _, subAccess := range access {
		grants, err := createGrantSubuserFromTeammate(resource, subAccess)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, grants...)
	}

	// Scope grants — only on the first (and only) page to avoid duplicate API
	// calls, and only when scope is in the sync filter.
	if opts.PageToken.Token == "" && !u.skipScopeResourceType {
		specificTeammate, err := u.client.GetSpecificTeammate(ctx, sgclient.Username(username), sgclient.OnBehalfOf(onBehalfOf))
		if err != nil {
			return nil, nil, fmt.Errorf("baton-sendgrid: failed to get teammate %s: %w", username, err)
		}

		var excluded []string
		for _, scope := range specificTeammate.Scopes {
			if isTeammateNonGrantScope(Scope(scope)) {
				excluded = append(excluded, scope)
				continue
			}
			scopeRs, err := scopeResource(Scope(scope))
			if err != nil {
				return nil, nil, err
			}
			rv = append(rv, grant.NewGrant(scopeRs, assignedEntitlement, resource.Id))
		}
		if len(excluded) > 0 {
			logger.Debug("baton-sendgrid: excluding non-grantable scopes", zap.Strings("scopes", excluded))
		}
	}

	// The scope List read this teammate's scopes under the same on-behalf-of,
	// so each scope emitted above has an "assigned" entitlement unless it was
	// granted between the two reads or the teammate was emitted under two
	// subusers at once (see shouldEmitTeammate). The SDK reports such a grant
	// as an aggregated warning; it affects only that sync.
	return rv, &rs.SyncOpResults{NextPageToken: nextToken}, nil
}

func (u *teammateBuilder) Delete(ctx context.Context, resourceId *v2.ResourceId, parentResourceID *v2.ResourceId) (annotations.Annotations, error) {
	l := ctxzap.Extract(ctx)

	if resourceId.ResourceType != teammateResourceType.Id {
		return nil, fmt.Errorf("baton-sendgrid: invalid resource type: expected %s, got %s", teammateResourceType.Id, resourceId.ResourceType)
	}

	username := resourceId.GetResource()
	if username == "" {
		return nil, fmt.Errorf("baton-sendgrid: missing resource ID (username)")
	}

	onBehalfOf, err := resolveOnBehalfOfByParentID(ctx, u.client, parentResourceID)
	if err != nil {
		l.Warn("baton-sendgrid: failed to resolve on-behalf-of subuser for teammate delete", zap.String("username", username), zap.Error(err))
		return nil, err
	}

	if err := u.client.DeleteTeammate(ctx, sgclient.Username(username), sgclient.OnBehalfOf(onBehalfOf)); err != nil {
		if status.Code(err) == codes.NotFound || strings.Contains(err.Error(), "teammate does not exist") {
			l.Debug("baton-sendgrid: teammate not found, may have been already deleted", zap.String("username", username))
			return nil, nil
		}
		return nil, fmt.Errorf("baton-sendgrid: failed to delete teammate %s: %w", username, err)
	}

	return nil, nil
}

func newTeammateBuilder(client SendGridClient, skipScopeResourceType bool) *teammateBuilder {
	return &teammateBuilder{
		client:                client,
		skipScopeResourceType: skipScopeResourceType,
	}
}

func createGrantSubuserFromTeammate(resource *v2.Resource, subAcess *models.TeammateSubuser) ([]*v2.Grant, error) {
	userId, err := rs.NewResourceID(subuserResourceType, subAcess.Id)
	if err != nil {
		return nil, err
	}

	rv := []*v2.Grant{
		grant.NewGrant(resource, accessEntitlement, userId),
	}

	return rv, nil
}
