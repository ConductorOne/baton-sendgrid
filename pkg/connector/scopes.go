package connector

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"
	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/conductorone/baton-sdk/pkg/session"
	ent "github.com/conductorone/baton-sdk/pkg/types/entitlement"
	"github.com/conductorone/baton-sdk/pkg/types/grant"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/conductorone/baton-sdk/pkg/types/sessions"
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
	// skipTeammateResourceType reports whether teammate is excluded from the
	// sync filter; no scope grant is emitted then, so teammates are not read.
	skipTeammateResourceType bool
}

const assignedEntitlement = "assigned"

func (r *scopeBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return scopeResourceType
}

// Page phases of scopeBuilder.List after the first (catalog) page.
const (
	scopePhaseParentTeammates  = "parent_teammates"
	scopePhaseSubusers         = "subusers"
	scopePhaseSubuserTeammates = "subuser_teammates"
)

// Session namespaces the scope catalog walk shares across its List pages.
const (
	scopeSessionParentPrefix   = "scope_catalog_parent:"   // username -> parent-scope teammate
	scopeSessionReadPrefix     = "scope_catalog_read:"     // username -> a sub-account read succeeded
	scopeSessionUnreadPrefix   = "scope_catalog_unread:"   // username -> first failed sub-account read
	scopeSessionSubusersPrefix = "scope_catalog_subusers:" // subuser page offset -> subuser usernames
)

// scopeReadFailure is a failed sub-account teammate read, kept with its gRPC
// code until the walk ends.
type scopeReadFailure struct {
	Code    uint32 `json:"code"`
	Message string `json:"message"`
}

// List emits the scope catalog: the static floor, the live GET /v3/scopes
// response, and every scope currently granted to a synced teammate. The last
// part gives each scope grant teammateBuilder.Grants emits a scope resource
// and an "assigned" entitlement, including scopes GET /v3/scopes omits (a live
// account reported billing.* on teammates but not in GET /v3/scopes).
func (r *scopeBuilder) List(ctx context.Context, _ *v2.ResourceId, opts rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	// Calls per page: the first page makes one GET /v3/scopes; a teammate page
	// makes one GET /v3/teammates (on behalf of a subuser in the subuser phase)
	// plus one GET /v3/teammates/{username} per teammate it reads; a subuser page
	// makes one GET /v3/subusers. A teammate page emits the scopes read on it
	// outside the static floor; one emitted again on a later page is harmless,
	// since the syncer stores resources by ID.
	bag := &pagination.Bag{}
	if err := bag.Unmarshal(opts.PageToken.Token); err != nil {
		return nil, nil, fmt.Errorf("baton-sendgrid: failed to parse scope page token: %w", err)
	}

	var (
		scopes []Scope
		err    error
	)
	state := bag.Current()
	switch {
	case state == nil:
		scopes, err = r.listCatalog(ctx, bag)
	case opts.Session == nil:
		return nil, nil, errors.New("baton-sendgrid: the scope catalog needs the session store")
	case state.ResourceTypeID == scopePhaseParentTeammates:
		scopes, err = r.listParentTeammateScopes(ctx, bag, state, opts.Session)
	case state.ResourceTypeID == scopePhaseSubusers:
		err = r.listSubuserPage(ctx, bag, state, opts.Session)
	case state.ResourceTypeID == scopePhaseSubuserTeammates:
		scopes, err = r.listSubuserTeammateScopes(ctx, bag, state, opts.Session)
	default:
		return nil, nil, fmt.Errorf("baton-sendgrid: unknown scope page phase %q", state.ResourceTypeID)
	}
	if err != nil {
		return nil, nil, err
	}
	if state != nil && bag.Current() == nil && (state.ResourceTypeID == scopePhaseSubusers || state.ResourceTypeID == scopePhaseSubuserTeammates) {
		if err := unreadSubuserTeammateErr(ctx, opts.Session); err != nil {
			return nil, nil, err
		}
	}

	rv := make([]*v2.Resource, 0, len(scopes))
	for _, scope := range scopes {
		rb, err := scopeResource(scope)
		if err != nil {
			return nil, nil, err
		}
		rv = append(rv, rb)
	}

	next, err := bag.Marshal()
	if err != nil {
		return nil, nil, err
	}
	return rv, &rs.SyncOpResults{NextPageToken: next}, nil
}

// listCatalog returns the static floor and the live GET /v3/scopes response,
// sorted, and queues the teammate walk when teammates are synced.
func (r *scopeBuilder) listCatalog(ctx context.Context, bag *pagination.Bag) ([]Scope, error) {
	// A failed GET /v3/scopes fails the List with the request's gRPC code, so
	// the syncer retries transient errors instead of syncing a smaller catalog.
	live, err := r.client.GetScopes(ctx)
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to list scopes: %w", err)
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

	// Without synced teammates no scope grant is emitted, so the scopes they
	// hold are not needed.
	if !r.skipTeammateResourceType {
		bag.Push(pagination.PageState{ResourceTypeID: scopePhaseParentTeammates})
	}
	return sortedScopes(catalog), nil
}

// listParentTeammateScopes reads one page of parent-scope teammates and
// returns their scopes outside the static floor.
func (r *scopeBuilder) listParentTeammateScopes(ctx context.Context, bag *pagination.Bag, state *pagination.PageState, ss sessions.SessionStore) ([]Scope, error) {
	teammates, next, err := r.client.GetTeammates(ctx, &pagination.Token{Token: state.Token}, "")
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to list teammates for scope catalog: %w", err)
	}

	parents := make(map[string]bool, len(teammates))
	observed := make(map[Scope]struct{})
	for _, tm := range teammates {
		parents[tm.Username] = true
		scopes, err := r.teammateScopes(ctx, tm.Username, "")
		if err != nil {
			return nil, err
		}
		addOffFloorScopes(observed, scopes)
	}
	if len(parents) > 0 {
		if err := session.SetManyJSON(ctx, ss, parents, sessions.WithPrefix(scopeSessionParentPrefix)); err != nil {
			return nil, fmt.Errorf("baton-sendgrid: failed to record parent-scope teammates: %w", err)
		}
	}

	// The client always returns a next offset, so an empty page ends the
	// listing, as in teammateBuilder.List.
	if len(teammates) == 0 || next == "" {
		_ = bag.Pop()
		if !r.ignoreSubusers {
			bag.Push(pagination.PageState{ResourceTypeID: scopePhaseSubusers})
		}
	} else if err := bag.Next(next); err != nil {
		return nil, err
	}
	return r.logOffFloorScopes(ctx, observed), nil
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

// listSubuserPage reads one page of subusers, records their usernames for the
// teammate pages that follow, and queues the first subuser's teammates.
func (r *scopeBuilder) listSubuserPage(ctx context.Context, bag *pagination.Bag, state *pagination.PageState, ss sessions.SessionStore) error {
	offset := subuserPageOffset(state.Token)
	subusers, next, err := r.client.GetSubusers(ctx, &pagination.Token{Token: offset})
	if err != nil {
		return fmt.Errorf("baton-sendgrid: failed to list subusers for scope catalog: %w", err)
	}

	if len(subusers) == 0 || next == "" {
		_ = bag.Pop()
	} else if err := bag.Next(next); err != nil {
		return err
	}
	if len(subusers) == 0 {
		return nil
	}

	usernames := make([]string, 0, len(subusers))
	for _, su := range subusers {
		usernames = append(usernames, su.Username)
	}
	if err := session.SetJSON(ctx, ss, offset, usernames, sessions.WithPrefix(scopeSessionSubusersPrefix)); err != nil {
		return fmt.Errorf("baton-sendgrid: failed to record subusers for scope catalog: %w", err)
	}
	bag.Push(pagination.PageState{ResourceTypeID: scopePhaseSubuserTeammates, ResourceID: subuserCursor(offset, 0)})
	return nil
}

// listSubuserTeammateScopes reads one page of a subuser's teammates (with
// on-behalf-of) and returns the scopes of its sub-account-only teammates
// outside the static floor. Parent-scope teammates were read at parent scope.
func (r *scopeBuilder) listSubuserTeammateScopes(ctx context.Context, bag *pagination.Bag, state *pagination.PageState, ss sessions.SessionStore) ([]Scope, error) {
	l := ctxzap.Extract(ctx)

	offset, index, err := parseSubuserCursor(state.ResourceID)
	if err != nil {
		return nil, err
	}
	usernames, err := r.subuserPage(ctx, ss, offset)
	if err != nil {
		return nil, err
	}
	if index >= len(usernames) {
		_ = bag.Pop()
		return nil, nil
	}
	subuser := usernames[index]

	teammates, next, err := r.client.GetTeammates(ctx, &pagination.Token{Token: state.Token}, sgclient.OnBehalfOf(subuser))
	if err != nil {
		// Same tolerance as teammateBuilder.listSubuserTeammates: a subuser the
		// key cannot list teammates for contributes none.
		if status.Code(err) != codes.PermissionDenied {
			return nil, fmt.Errorf("baton-sendgrid: failed to list teammates for subuser %s for scope catalog: %w", subuser, err)
		}
		l.Debug("baton-sendgrid: missing permission to list teammates for subuser, skipping its scopes", zap.String("subuser_username", subuser), zap.Error(err))
		teammates, next = nil, ""
	}

	observed, err := r.readSubuserTeammates(ctx, ss, subuser, teammates)
	if err != nil {
		return nil, err
	}

	if len(teammates) == 0 || next == "" {
		_ = bag.Pop()
		if index+1 < len(usernames) {
			bag.Push(pagination.PageState{ResourceTypeID: scopePhaseSubuserTeammates, ResourceID: subuserCursor(offset, index+1)})
		}
	} else if err := bag.Next(next); err != nil {
		return nil, err
	}
	return r.logOffFloorScopes(ctx, observed), nil
}

// readSubuserTeammates reads the sub-account-only teammates of one page. Such
// a teammate is read under every subuser that lists it, so the catalog does
// not depend on which subuser emits it. The teammate builder reads it under
// only one of them, so a failed read is recorded and is an error only when no
// read of that teammate succeeded by the end of the walk.
func (r *scopeBuilder) readSubuserTeammates(ctx context.Context, ss sessions.SessionStore, subuser string, teammates []*models.Teammate) (map[Scope]struct{}, error) {
	l := ctxzap.Extract(ctx)
	observed := make(map[Scope]struct{})
	if len(teammates) == 0 {
		return observed, nil
	}

	usernames := make([]string, 0, len(teammates))
	for _, tm := range teammates {
		usernames = append(usernames, tm.Username)
	}
	slices.Sort(usernames)
	usernames = slices.Compact(usernames)
	parents, err := session.GetManyJSON[bool](ctx, ss, usernames, sessions.WithPrefix(scopeSessionParentPrefix))
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to look up parent-scope teammates: %w", err)
	}

	read := make(map[string]bool)
	failed := make(map[string]scopeReadFailure)
	obo := sgclient.OnBehalfOf(subuser)
	for _, tm := range teammates {
		if parents[tm.Username] {
			continue
		}
		scopes, err := r.teammateScopes(ctx, tm.Username, obo)
		if err != nil {
			if _, seen := failed[tm.Username]; !seen {
				failed[tm.Username] = scopeReadFailure{Code: uint32(status.Code(err)), Message: err.Error()}
			}
			l.Debug("baton-sendgrid: failed to read subuser teammate scopes", zap.String("subuser_username", subuser), zap.String("username", tm.Username), zap.Error(err))
			continue
		}
		read[tm.Username] = true
		addOffFloorScopes(observed, scopes)
	}

	if len(read) > 0 {
		if err := session.SetManyJSON(ctx, ss, read, sessions.WithPrefix(scopeSessionReadPrefix)); err != nil {
			return nil, fmt.Errorf("baton-sendgrid: failed to record subuser teammate reads: %w", err)
		}
	}
	if len(failed) > 0 {
		// Keep the first failure recorded for each teammate.
		keys := slices.Sorted(maps.Keys(failed))
		earlier, err := session.GetManyJSON[scopeReadFailure](ctx, ss, keys, sessions.WithPrefix(scopeSessionUnreadPrefix))
		if err != nil {
			return nil, fmt.Errorf("baton-sendgrid: failed to look up subuser teammate read failures: %w", err)
		}
		for username := range earlier {
			delete(failed, username)
		}
		if err := session.SetManyJSON(ctx, ss, failed, sessions.WithPrefix(scopeSessionUnreadPrefix)); err != nil {
			return nil, fmt.Errorf("baton-sendgrid: failed to record subuser teammate read failures: %w", err)
		}
	}
	return observed, nil
}

// unreadSubuserTeammateErr runs once, when the walk ends: it returns the first
// recorded read failure, by username, of a teammate no read succeeded for.
func unreadSubuserTeammateErr(ctx context.Context, ss sessions.SessionStore) error {
	failures, err := session.GetAllJSON[scopeReadFailure](ctx, ss, sessions.WithPrefix(scopeSessionUnreadPrefix))
	if err != nil {
		return fmt.Errorf("baton-sendgrid: failed to look up subuser teammate read failures: %w", err)
	}
	if len(failures) == 0 {
		return nil
	}

	usernames := slices.Sorted(maps.Keys(failures))
	read, err := session.GetManyJSON[bool](ctx, ss, usernames, sessions.WithPrefix(scopeSessionReadPrefix))
	if err != nil {
		return fmt.Errorf("baton-sendgrid: failed to look up subuser teammate reads: %w", err)
	}
	for _, username := range usernames {
		if !read[username] {
			f := failures[username]
			return status.Error(codes.Code(f.Code), f.Message)
		}
	}
	return nil
}

// subuserPage returns the subuser usernames listSubuserPage recorded for a
// page offset, listing that page again if the session has none.
func (r *scopeBuilder) subuserPage(ctx context.Context, ss sessions.SessionStore, offset string) ([]string, error) {
	usernames, found, err := session.GetJSON[[]string](ctx, ss, offset, sessions.WithPrefix(scopeSessionSubusersPrefix))
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to look up subusers for scope catalog: %w", err)
	}
	if found {
		return usernames, nil
	}

	subusers, _, err := r.client.GetSubusers(ctx, &pagination.Token{Token: offset})
	if err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to list subusers for scope catalog: %w", err)
	}
	usernames = make([]string, 0, len(subusers))
	for _, su := range subusers {
		usernames = append(usernames, su.Username)
	}
	if err := session.SetJSON(ctx, ss, offset, usernames, sessions.WithPrefix(scopeSessionSubusersPrefix)); err != nil {
		return nil, fmt.Errorf("baton-sendgrid: failed to record subusers for scope catalog: %w", err)
	}
	return usernames, nil
}

func subuserPageOffset(token string) string {
	if token == "" {
		return "0"
	}
	return token
}

// subuserCursor identifies a subuser by its subuser page offset and its index
// on that page.
func subuserCursor(offset string, index int) string {
	return offset + "/" + strconv.Itoa(index)
}

func parseSubuserCursor(cursor string) (string, int, error) {
	offset, index, ok := strings.Cut(cursor, "/")
	if !ok {
		return "", 0, fmt.Errorf("baton-sendgrid: invalid subuser cursor %q in scope page token", cursor)
	}
	i, err := strconv.Atoi(index)
	if err != nil || i < 0 {
		return "", 0, fmt.Errorf("baton-sendgrid: invalid subuser cursor %q in scope page token", cursor)
	}
	return offset, i, nil
}

// addOffFloorScopes adds the grantable scopes outside the static floor; the
// first page already emitted the floor.
func addOffFloorScopes(observed map[Scope]struct{}, scopes []string) {
	for _, s := range scopes {
		scope := Scope(s)
		if isTeammateNonGrantScope(scope) {
			continue
		}
		if _, ok := SendGridScopes[scope]; ok {
			continue
		}
		observed[scope] = struct{}{}
	}
}

func (r *scopeBuilder) logOffFloorScopes(ctx context.Context, observed map[Scope]struct{}) []Scope {
	scopes := sortedScopes(observed)
	if len(scopes) > 0 {
		ctxzap.Extract(ctx).Debug("baton-sendgrid: adding teammate scopes outside the static catalog", zap.Int("count", len(scopes)))
	}
	return scopes
}

func sortedScopes(set map[Scope]struct{}) []Scope {
	return slices.Sorted(maps.Keys(set))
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

func newScopeBuilder(c SendGridClient, ignoreSubusers bool, skipTeammateResourceType bool) *scopeBuilder {
	return &scopeBuilder{
		resourceType:             scopeResourceType,
		client:                   c,
		ignoreSubusers:           ignoreSubusers,
		skipTeammateResourceType: skipTeammateResourceType,
	}
}
