package connector

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	"github.com/conductorone/baton-sdk/pkg/connectorbuilder"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
)

// Account creation profile keys for SSO teammates. Each maps one-to-one onto
// a field of the POST /v3/sso/teammates request body; emailKey and isAdminKey
// live in helper.go because they double as teammate profile keys at sync time.
const (
	firstNameKey = "first_name"
	lastNameKey  = "last_name"
	personaKey   = "persona"
	scopesKey    = "scopes"
)

// ssoPersonas are the persona values SendGrid accepts. Only the SSO Teammates
// API takes a persona; the email invitation endpoint does not.
var ssoPersonas = []string{"accountant", "developer", "marketer", "observer"}

// ssoTeammateInvitationBuilder owns account creation through SendGrid's SSO
// Teammates API, which is separate from the email invitation API served by
// teammateInvitationBuilder. The SDK keys account managers by resource type,
// so a create-account request picks one of the two by naming its resource
// type (teammate_invitation or sso_teammate_invitation).
type ssoTeammateInvitationBuilder struct {
	client SendGridClient
}

func (u *ssoTeammateInvitationBuilder) ResourceType(ctx context.Context) *v2.ResourceType {
	return ssoTeammateInvitationResourceType
}

// List never emits anything: SendGrid has no list endpoint for SSO teammates,
// and the ones that exist are already synced under teammateResourceType with
// is_sso set. Returning an empty page here is therefore the complete, correct
// result for this type, not an error path swallowing data.
func (u *ssoTeammateInvitationBuilder) List(_ context.Context, _ *v2.ResourceId, _ rs.SyncOpAttrs) ([]*v2.Resource, *rs.SyncOpResults, error) {
	return []*v2.Resource{}, &rs.SyncOpResults{}, nil
}

func (u *ssoTeammateInvitationBuilder) Entitlements(_ context.Context, _ *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Entitlement, *rs.SyncOpResults, error) {
	return nil, &rs.SyncOpResults{}, nil
}

func (u *ssoTeammateInvitationBuilder) Grants(_ context.Context, _ *v2.Resource, _ rs.SyncOpAttrs) ([]*v2.Grant, *rs.SyncOpResults, error) {
	return nil, &rs.SyncOpResults{}, nil
}

// CreateAccountCapabilityDetails must match teammateInvitationBuilder's: the
// SDK reports the details of an arbitrary account manager for the whole
// connector.
func (u *ssoTeammateInvitationBuilder) CreateAccountCapabilityDetails(_ context.Context) (*v2.CredentialDetailsAccountProvisioning, annotations.Annotations, error) {
	return &v2.CredentialDetailsAccountProvisioning{
		SupportedCredentialOptions: []v2.CapabilityDetailCredentialOption{
			v2.CapabilityDetailCredentialOption_CAPABILITY_DETAIL_CREDENTIAL_OPTION_NO_PASSWORD,
		},
		PreferredCredentialOption: v2.CapabilityDetailCredentialOption_CAPABILITY_DETAIL_CREDENTIAL_OPTION_NO_PASSWORD,
	}, nil, nil
}

// CreateAccount creates an SSO teammate through POST /v3/sso/teammates. The
// teammate's email must match the identity assigned to them in the account's
// IdP; SendGrid creates the teammate immediately and sends no invitation, so
// the result is the live teammate resource (type teammate) that the next sync
// will emit, rather than a resource of this builder's own type.
func (u *ssoTeammateInvitationBuilder) CreateAccount(
	ctx context.Context,
	accountInfo *v2.AccountInfo,
	credentialOptions *v2.LocalCredentialOptions,
) (
	connectorbuilder.CreateAccountResponse,
	[]*v2.PlaintextData,
	annotations.Annotations,
	error,
) {
	if accountInfo == nil {
		return nil, nil, nil, fmt.Errorf("baton-sendgrid: accountInfo cannot be nil")
	}

	// Extract primary email, falling back to the first one listed.
	email := ""
	for _, e := range accountInfo.GetEmails() {
		if e.GetIsPrimary() {
			email = e.GetAddress()
			break
		}
	}
	if email == "" && len(accountInfo.GetEmails()) > 0 {
		email = accountInfo.GetEmails()[0].GetAddress()
	}
	if email == "" {
		return nil, nil, nil, fmt.Errorf("baton-sendgrid: email is required to create an SSO teammate")
	}

	profile := accountProfile(accountInfo)

	firstName, err := profileString(profile, firstNameKey)
	if err != nil {
		return nil, nil, nil, err
	}
	lastName, err := profileString(profile, lastNameKey)
	if err != nil {
		return nil, nil, nil, err
	}
	if firstName == "" || lastName == "" {
		return nil, nil, nil, fmt.Errorf("baton-sendgrid: %s and %s are required to create an SSO teammate", firstNameKey, lastNameKey)
	}

	isAdmin, err := profileBool(profile, isAdminKey, DefaultTeammateIsAdmin)
	if err != nil {
		return nil, nil, nil, err
	}

	persona, err := profileString(profile, personaKey)
	if err != nil {
		return nil, nil, nil, err
	}
	persona = strings.ToLower(persona)
	if persona != "" && !slices.Contains(ssoPersonas, persona) {
		return nil, nil, nil, fmt.Errorf("baton-sendgrid: unknown %s %q; expected one of %s", personaKey, persona, strings.Join(ssoPersonas, ", "))
	}

	scopes, err := profileStringList(profile, scopesKey)
	if err != nil {
		return nil, nil, nil, err
	}

	body := models.SSOTeammateCreate{
		Email:     email,
		FirstName: firstName,
		LastName:  lastName,
		IsAdmin:   isAdmin,
	}

	// SendGrid rejects a body that combines is_admin with a persona or scopes,
	// or a persona with scopes, so send at most one of the three, with the
	// same precedence as the email invitation, where scopes are ignored for
	// admins. When none is set nothing is sent and SendGrid applies its own
	// default; the connector does not substitute one.
	switch {
	case isAdmin:
	case persona != "":
		body.Persona = persona
	default:
		body.Scopes = scopes
	}

	teammate, err := u.client.CreateSSOTeammate(ctx, body)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("baton-sendgrid: failed to create SSO teammate: %w", err)
	}

	// The SSO create response carries no username: an SSO teammate's email
	// is its username, which is also the teammate resource ID the sync
	// emits, so fill it in to keep the returned resource matchable.
	if teammate.Email == "" {
		teammate.Email = email
	}
	if teammate.Username == "" {
		teammate.Username = teammate.Email
	}
	teammate.IsSso = true

	res, err := teammateResource(&teammate.Teammate, nil, "")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("baton-sendgrid: failed to build SSO teammate resource: %w", err)
	}

	return &v2.CreateAccountResponse_SuccessResult{Resource: res}, nil, nil, nil
}

func newSSOTeammateInvitationBuilder(client SendGridClient) *ssoTeammateInvitationBuilder {
	return &ssoTeammateInvitationBuilder{
		client: client,
	}
}

// accountProfile returns the AccountInfo profile as a map, or an empty map
// when no profile was sent, so lookups never need a nil check.
func accountProfile(accountInfo *v2.AccountInfo) map[string]interface{} {
	if accountInfo.GetProfile() == nil {
		return map[string]interface{}{}
	}

	return accountInfo.GetProfile().AsMap()
}

func profileString(profile map[string]interface{}, key string) (string, error) {
	v, ok := profile[key]
	if !ok || v == nil {
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("baton-sendgrid: %s must be a string, got %T", key, v)
	}

	return strings.TrimSpace(s), nil
}

func profileBool(profile map[string]interface{}, key string, defaultValue bool) (bool, error) {
	v, ok := profile[key]
	if !ok || v == nil {
		return defaultValue, nil
	}
	b, ok := v.(bool)
	if !ok {
		return false, fmt.Errorf("baton-sendgrid: %s must be a boolean, got %T", key, v)
	}

	return b, nil
}

// profileStringList reads a list of non-empty strings; blank entries are
// dropped so a UI that submits an empty row does not produce an invalid scope.
func profileStringList(profile map[string]interface{}, key string) ([]string, error) {
	v, ok := profile[key]
	if !ok || v == nil {
		return nil, nil
	}
	list, ok := v.([]interface{})
	if !ok {
		return nil, fmt.Errorf("baton-sendgrid: %s must be a list, got %T", key, v)
	}

	var out []string
	for _, item := range list {
		s, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("baton-sendgrid: %s item must be a string, got %T", key, item)
		}
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}

	return out, nil
}
