package connector

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// vendorTextServer answers every request with status and body, as SendGrid
// states a missing teammate or invitation.
func vendorTextServer(t *testing.T, status int, body string) *sgclient.SendGridClient {
	t.Helper()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	client, err := sgclient.NewClient(ctxzap.ToContext(context.Background(), zap.NewNop()), srv.URL, "test-api-key")
	require.NoError(t, err)
	return client
}

// TestTeammateBuilder_Delete_MatchesVendorNotFoundText proves the delete is a
// no-op on SendGrid's "teammate does not exist" even when the status does not
// map to NotFound, so the text match still reaches the caller.
func TestTeammateBuilder_Delete_MatchesVendorNotFoundText(t *testing.T) {
	ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
	client := vendorTextServer(t, http.StatusBadRequest, `{"errors":[{"field":null,"message":"teammate does not exist"}]}`)

	annos, err := newTeammateBuilder(client, true).Delete(ctx, &v2.ResourceId{ResourceType: teammateResourceType.Id, Resource: "gone@example.com"}, nil)

	require.NoError(t, err)
	require.Empty(t, annos)
}

// TestTeammateInvitationBuilder_Delete_MatchesVendorNotFoundText proves the
// same for the pending invitation delete, whose only not-found signal is
// SendGrid's "unable to find pending invite".
func TestTeammateInvitationBuilder_Delete_MatchesVendorNotFoundText(t *testing.T) {
	ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
	client := vendorTextServer(t, http.StatusNotFound, `{"errors":[{"field":null,"message":"unable to find pending invite"}]}`)

	annos, err := newTeammateInvitationBuilder(client).Delete(ctx, &v2.ResourceId{ResourceType: teammateInvitationResourceType.Id, Resource: "token-1"})

	require.NoError(t, err)
	require.Empty(t, annos)
}
