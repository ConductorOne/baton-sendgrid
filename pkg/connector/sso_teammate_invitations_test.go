package connector

import (
	"context"
	"errors"
	"testing"

	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/conductorone/baton-sdk/pkg/annotations"
	rs "github.com/conductorone/baton-sdk/pkg/types/resource"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// ssoFakeClient records CreateSSOTeammate calls so a test can assert the body
// sent to SendGrid without hitting the real API.
type ssoFakeClient struct {
	SendGridClient

	creates []models.SSOTeammateCreate
	err     error
	// response is returned when set; otherwise the fake echoes the request as
	// SendGrid does, minus the username.
	response *models.SSOTeammate
}

func (f *ssoFakeClient) CreateSSOTeammate(_ context.Context, teammate models.SSOTeammateCreate) (*models.SSOTeammate, error) {
	f.creates = append(f.creates, teammate)
	if f.err != nil {
		return nil, f.err
	}
	if f.response != nil {
		return f.response, nil
	}
	return &models.SSOTeammate{
		Teammate: models.Teammate{
			Email:     teammate.Email,
			FirstName: teammate.FirstName,
			LastName:  teammate.LastName,
			IsAdmin:   teammate.IsAdmin,
			IsSso:     true,
		},
		Scopes: teammate.Scopes,
	}, nil
}

func ssoAccountInfo(t *testing.T, email string, profile map[string]interface{}) *v2.AccountInfo {
	t.Helper()

	info := &v2.AccountInfo{}
	if email != "" {
		info.Emails = []*v2.AccountInfo_Email{{Address: email, IsPrimary: true}}
	}
	if profile != nil {
		p, err := structpb.NewStruct(profile)
		require.NoError(t, err)
		info.Profile = p
	}
	return info
}

func ssoSuccessResource(t *testing.T, resp interface{}) *v2.Resource {
	t.Helper()

	success, ok := resp.(*v2.CreateAccountResponse_SuccessResult)
	require.True(t, ok, "expected a SuccessResult, got %T", resp)
	return success.Resource
}

func TestSSOTeammateInvitationBuilder_ResourceType(t *testing.T) {
	b := newSSOTeammateInvitationBuilder(&ssoFakeClient{})
	rt := b.ResourceType(context.Background())

	require.Equal(t, "sso_teammate_invitation", rt.Id)
	require.Equal(t, "SSO Teammate Invitation", rt.DisplayName)

	skip := &v2.SkipEntitlementsAndGrants{}
	annos := annotations.Annotations(rt.GetAnnotations())
	ok, err := annos.Pick(skip)
	require.NoError(t, err)
	require.True(t, ok, "resource type must carry SkipEntitlementsAndGrants")
}

func TestSSOTeammateInvitationBuilder_SyncIsEmpty(t *testing.T) {
	b := newSSOTeammateInvitationBuilder(&ssoFakeClient{})
	ctx := context.Background()

	resources, results, err := b.List(ctx, nil, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.Empty(t, resources)
	require.NotNil(t, results)
	require.Empty(t, results.NextPageToken)

	ents, entResults, err := b.Entitlements(ctx, &v2.Resource{}, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.Empty(t, ents)
	require.NotNil(t, entResults)

	grants, grantResults, err := b.Grants(ctx, &v2.Resource{}, rs.SyncOpAttrs{})
	require.NoError(t, err)
	require.Empty(t, grants)
	require.NotNil(t, grantResults)
}

// The SDK reports the credential details of an arbitrary account manager for
// the whole connector, so the two managers must agree.
func TestSSOTeammateInvitationBuilder_CapabilityDetailsMatchInvitations(t *testing.T) {
	ctx := context.Background()

	ssoDetails, _, err := newSSOTeammateInvitationBuilder(&ssoFakeClient{}).CreateAccountCapabilityDetails(ctx)
	require.NoError(t, err)
	inviteDetails, _, err := newTeammateInvitationBuilder(&ssoFakeClient{}).CreateAccountCapabilityDetails(ctx)
	require.NoError(t, err)

	require.Equal(t, inviteDetails.GetSupportedCredentialOptions(), ssoDetails.GetSupportedCredentialOptions())
	require.Equal(t, inviteDetails.GetPreferredCredentialOption(), ssoDetails.GetPreferredCredentialOption())
}

func TestSSOTeammateInvitationBuilder_CreateAccount(t *testing.T) {
	base := map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe"}
	withBase := func(extra map[string]interface{}) map[string]interface{} {
		m := map[string]interface{}{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	tests := []struct {
		name    string
		profile map[string]interface{}
		want    models.SSOTeammateCreate
	}{
		{
			name:    "nothing set sends no permissions so SendGrid applies its own default",
			profile: withBase(nil),
			want:    models.SSOTeammateCreate{Email: "a@example.com", FirstName: "Jane", LastName: "Doe"},
		},
		{
			name:    "explicit scopes are passed through and blanks dropped",
			profile: withBase(map[string]interface{}{scopesKey: []interface{}{"mail.send", " ", "templates.read"}}),
			want:    models.SSOTeammateCreate{Email: "a@example.com", FirstName: "Jane", LastName: "Doe", Scopes: []string{"mail.send", "templates.read"}},
		},
		{
			name:    "is_admin sends neither scopes nor persona",
			profile: withBase(map[string]interface{}{isAdminKey: true, scopesKey: []interface{}{"mail.send"}, personaKey: "developer"}),
			want:    models.SSOTeammateCreate{Email: "a@example.com", FirstName: "Jane", LastName: "Doe", IsAdmin: true},
		},
		{
			name:    "persona sends persona and no scopes",
			profile: withBase(map[string]interface{}{personaKey: "Developer", scopesKey: []interface{}{"mail.send"}}),
			want:    models.SSOTeammateCreate{Email: "a@example.com", FirstName: "Jane", LastName: "Doe", Persona: "developer"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &ssoFakeClient{}
			b := newSSOTeammateInvitationBuilder(client)

			resp, _, _, err := b.CreateAccount(context.Background(), ssoAccountInfo(t, "a@example.com", tc.profile), nil)
			require.NoError(t, err)

			require.Len(t, client.creates, 1)
			require.Equal(t, tc.want, client.creates[0])

			// The result is the live teammate the next sync will emit, keyed
			// by its username (the email), not a resource of this type.
			res := ssoSuccessResource(t, resp)
			require.Equal(t, teammateResourceType.Id, res.Id.ResourceType)
			require.Equal(t, "a@example.com", res.Id.Resource)
			require.Nil(t, res.ParentResourceId)
			require.Equal(t, true, res.GetProfile().GetFields()["is_sso"].GetBoolValue())
			require.Equal(t, tc.want.IsAdmin, res.GetProfile().GetFields()[isAdminKey].GetBoolValue())
		})
	}
}

func TestSSOTeammateInvitationBuilder_UsesUsernameFromResponseWhenPresent(t *testing.T) {
	client := &ssoFakeClient{
		response: &models.SSOTeammate{Teammate: models.Teammate{Username: "jane", Email: "a@example.com", IsSso: true}},
	}
	b := newSSOTeammateInvitationBuilder(client)

	resp, _, _, err := b.CreateAccount(context.Background(), ssoAccountInfo(t, "a@example.com", map[string]interface{}{
		firstNameKey: "Jane", lastNameKey: "Doe",
	}), nil)
	require.NoError(t, err)
	require.Equal(t, "jane", ssoSuccessResource(t, resp).Id.Resource)
}

func TestSSOTeammateInvitationBuilder_CreateAccountErrors(t *testing.T) {
	tests := []struct {
		name    string
		info    *v2.AccountInfo
		wantErr string
	}{
		{
			name:    "nil account info",
			info:    nil,
			wantErr: "accountInfo cannot be nil",
		},
		{
			name:    "missing email",
			info:    ssoAccountInfo(t, "", map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe"}),
			wantErr: "email is required",
		},
		{
			name:    "missing names",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: "Jane"}),
			wantErr: "first_name and last_name are required",
		},
		{
			name:    "unknown persona",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe", personaKey: "superuser"}),
			wantErr: `unknown persona "superuser"`,
		},
		{
			name:    "first_name wrong type",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: 1, lastNameKey: "Doe"}),
			wantErr: "first_name must be a string",
		},
		{
			name:    "is_admin wrong type",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe", isAdminKey: "yes"}),
			wantErr: "is_admin must be a boolean",
		},
		{
			name:    "persona wrong type",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe", personaKey: 1}),
			wantErr: "persona must be a string",
		},
		{
			name:    "scopes wrong type",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe", scopesKey: "mail.send"}),
			wantErr: "scopes must be a list",
		},
		{
			name:    "scope item wrong type",
			info:    ssoAccountInfo(t, "a@example.com", map[string]interface{}{firstNameKey: "Jane", lastNameKey: "Doe", scopesKey: []interface{}{1}}),
			wantErr: "scopes item must be a string",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := &ssoFakeClient{}
			b := newSSOTeammateInvitationBuilder(client)

			_, _, _, err := b.CreateAccount(context.Background(), tc.info, nil)
			require.Error(t, err)
			require.Contains(t, err.Error(), "baton-sendgrid: ")
			require.Contains(t, err.Error(), tc.wantErr)
			require.Empty(t, client.creates, "a rejected request must not reach SendGrid")
		})
	}
}

func TestSSOTeammateInvitationBuilder_APIErrorIsPropagated(t *testing.T) {
	apiErr := errors.New("boom")
	b := newSSOTeammateInvitationBuilder(&ssoFakeClient{err: apiErr})

	_, _, _, err := b.CreateAccount(context.Background(), ssoAccountInfo(t, "a@example.com", map[string]interface{}{
		firstNameKey: "Jane", lastNameKey: "Doe",
	}), nil)
	require.ErrorIs(t, err, apiErr)
	require.Contains(t, err.Error(), "baton-sendgrid: failed to create SSO teammate")
}
