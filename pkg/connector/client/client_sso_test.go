package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/conductorone/baton-sendgrid/pkg/connector/models"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestCreateSSOTeammate(t *testing.T) {
	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotBody   map[string]interface{}
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get(AuthHeaderName)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotBody))

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{
			"first_name": "Jane",
			"last_name": "Doe",
			"email": "jane@example.com",
			"is_admin": false,
			"is_sso": true,
			"scopes": ["mail.send"],
			"has_restricted_subuser_access": false
		}`))
	}))
	defer server.Close()

	c, err := NewClient(context.Background(), server.URL, "test-key")
	require.NoError(t, err)

	got, err := c.CreateSSOTeammate(context.Background(), models.SSOTeammateCreate{
		Email:     "jane@example.com",
		FirstName: "Jane",
		LastName:  "Doe",
		Scopes:    []string{"mail.send"},
	})
	require.NoError(t, err)

	require.Equal(t, http.MethodPost, gotMethod)
	require.Equal(t, "/"+SSOTeammatesEndpoint, gotPath)
	require.Equal(t, "Bearer test-key", gotAuth)

	// SendGrid rejects a body that mixes is_admin, persona and scopes, so
	// the unused ones must be absent, not sent as empty values.
	require.Equal(t, map[string]interface{}{
		"email":      "jane@example.com",
		"first_name": "Jane",
		"last_name":  "Doe",
		"is_admin":   false,
		"scopes":     []interface{}{"mail.send"},
	}, gotBody)

	require.Equal(t, "jane@example.com", got.Email)
	require.True(t, got.IsSso)
	require.False(t, got.IsAdmin)
	require.Equal(t, []string{"mail.send"}, got.Scopes)
	require.Empty(t, got.Username, "SendGrid returns no username for a new SSO teammate")
}

func TestCreateSSOTeammate_AdminAndPersonaOmitScopes(t *testing.T) {
	var bodies []map[string]interface{}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]interface{}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		bodies = append(bodies, body)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"email": "jane@example.com", "is_sso": true}`))
	}))
	defer server.Close()

	c, err := NewClient(context.Background(), server.URL, "test-key")
	require.NoError(t, err)

	_, err = c.CreateSSOTeammate(context.Background(), models.SSOTeammateCreate{Email: "jane@example.com", FirstName: "Jane", LastName: "Doe", IsAdmin: true})
	require.NoError(t, err)
	_, err = c.CreateSSOTeammate(context.Background(), models.SSOTeammateCreate{Email: "jane@example.com", FirstName: "Jane", LastName: "Doe", Persona: "developer"})
	require.NoError(t, err)

	require.Len(t, bodies, 2)
	require.Equal(t, true, bodies[0]["is_admin"])
	require.NotContains(t, bodies[0], "scopes")
	require.NotContains(t, bodies[0], "persona")

	require.Equal(t, "developer", bodies[1]["persona"])
	require.Equal(t, false, bodies[1]["is_admin"])
	require.NotContains(t, bodies[1], "scopes")
}

func TestCreateSSOTeammate_ErrorCarriesVendorDetail(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors": [{"field": "email", "message": "teammate already exists"}]}`))
	}))
	defer server.Close()

	c, err := NewClient(context.Background(), server.URL, "test-key")
	require.NoError(t, err)

	_, err = c.CreateSSOTeammate(context.Background(), models.SSOTeammateCreate{Email: "jane@example.com", FirstName: "Jane", LastName: "Doe"})
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Contains(t, err.Error(), "teammate already exists")
}
