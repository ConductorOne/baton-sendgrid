package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errorSurfaceHandler serves one fixed response. Each test case starts its own
// server, so uhttp's per-URL cache of 200 GETs never crosses cases.
type errorSurfaceHandler struct {
	status int
	body   string
}

func (h *errorSurfaceHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(h.status)
	if h.body != "" {
		_, _ = w.Write([]byte(h.body))
	}
}

// newTestClient points a real SendGridClient (uhttp BaseHttpClient included)
// at an httptest server so every response shape below exercises the exact
// production doRequest path.
func newTestClient(t *testing.T, status int, body string) *SendGridClient {
	t.Helper()

	srv := httptest.NewServer(&errorSurfaceHandler{status: status, body: body})
	t.Cleanup(srv.Close)

	ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
	c, err := NewClient(ctx, srv.URL, "test-api-key")
	require.NoError(t, err)

	return c
}

func TestDoRequest_FlatEnvelope4xx_CarriesVendorMessageAndTargetStaysZero(t *testing.T) {
	// An error-status body is never decoded into the success target, and the
	// flat {"message": ...} envelope's reason reaches the caller.
	c := newTestClient(t, http.StatusUnauthorized, `{"message":"authorization required"}`)

	var res models.ScopesResponse
	err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

	require.Error(t, err)
	require.Contains(t, err.Error(), "authorization required")
	require.Equal(t, codes.Unauthenticated, status.Code(err))
	require.Zero(t, res.Scopes, "error-status body must not populate the success target")
}

func TestDoRequest_FieldedEnvelope4xx_NoJsonLiteral(t *testing.T) {
	// Fielded error detail renders as "field: x, message: ..." with no
	// literal ".json" in the text.
	c := newTestClient(t, http.StatusForbidden, `{"errors":[{"field":"x","message":"authorization required"}]}`)

	var res models.ScopesResponse
	err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

	require.Error(t, err)
	require.Contains(t, err.Error(), "field: x, message: authorization required")
	require.NotContains(t, err.Error(), ".json")
	require.Equal(t, codes.PermissionDenied, status.Code(err))
}

func TestDoRequest_EmptyBody502_StatusErrorSurvives(t *testing.T) {
	// The join falls back cleanly when the error body carries no parseable
	// envelope: the uhttp status error is returned, no panic.
	c := newTestClient(t, http.StatusBadGateway, "")

	var res models.ScopesResponse
	err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

	require.Error(t, err)
	require.Contains(t, err.Error(), "502")
	require.Equal(t, codes.Unavailable, status.Code(err))
}

func TestDoRequest_2xxUndecodableBody_WrappedErrorNotSilentEmpty(t *testing.T) {
	// A 2xx with an undecodable body returns an error, never an empty result.
	c := newTestClient(t, http.StatusOK, `not-json`)

	var res models.ScopesResponse
	err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

	require.Error(t, err)
	require.Contains(t, err.Error(), "decoding response into")
}

// TestDoRequest_2xxEmptyBodyWithDecodeTarget_WrappedErrorNotSilentEmpty
// proves an empty 2xx body with a decode target is an error, so a read such as
// GetSpecificTeammate never returns an empty result for it.
func TestDoRequest_2xxEmptyBodyWithDecodeTarget_WrappedErrorNotSilentEmpty(t *testing.T) {
	c := newTestClient(t, http.StatusOK, "")

	var res models.ScopesResponse
	err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

	require.Error(t, err)
	require.Contains(t, err.Error(), "empty response body where JSON was expected")
	require.Equal(t, models.ScopesResponse{}, res, "zero-valued target on the empty-body error")
}

// TestDoRequest_NilDecodeTarget_SkipsDecode proves a nil decode target skips
// decoding on any 2xx body, as calls that expect no response body
// (DeleteTeammate, SetTeammateScopes, ...) require.
func TestDoRequest_NilDecodeTarget_SkipsDecode(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
	}{
		{name: "200 non-empty body", status: http.StatusOK, body: `{"foo":"bar"}`},
		{name: "204 empty body", status: http.StatusNoContent, body: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, tc.status, tc.body)

			err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), nil, nil)

			require.NoError(t, err)
		})
	}
}

// TestDoRequest_RateLimitAndServerErrors_JoinVendorDetailPreservingGrpcCode
// proves 429 and 5xx responses carry the vendor detail and keep the
// codes.Unavailable that uhttp.GrpcCodeFromHTTPStatus assigns them.
func TestDoRequest_RateLimitAndServerErrors_JoinVendorDetailPreservingGrpcCode(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		wantCode codes.Code
	}{
		{name: "429", status: http.StatusTooManyRequests, wantCode: codes.Unavailable},
		{name: "500", status: http.StatusInternalServerError, wantCode: codes.Unavailable},
		{name: "503", status: http.StatusServiceUnavailable, wantCode: codes.Unavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, tc.status, `{"message":"vendor says slow down"}`)

			var res models.ScopesResponse
			err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

			require.Error(t, err)
			require.Contains(t, err.Error(), "vendor says slow down")
			require.Equal(t, tc.wantCode, status.Code(err))
			require.Zero(t, res.Scopes)
		})
	}
}

func TestCustomErr_ErrorRendering(t *testing.T) {
	require.Equal(t, "", CustomErr{}.Error())
	require.Equal(t, "flat only", CustomErr{Message: "flat only"}.Error())
	require.Equal(t, "unauthorized", CustomErr{Errors: []CustomErrField{{Message: "unauthorized"}}}.Error(), "an empty field is omitted")
	require.Equal(t, "access forbidden", CustomErr{Errors: []CustomErrField{{Field: "null", Message: "access forbidden"}}}.Error(), `a "null" field is omitted`)
	require.Equal(t,
		"field: a, message: one; field: b, message: two",
		CustomErr{Errors: []CustomErrField{{Field: "a", Message: "one"}, {Field: "b", Message: "two"}}}.Error())
	require.True(t, strings.Contains(CustomErr{Message: "m", Errors: []CustomErrField{{Field: "f", Message: "g"}}}.Error(), "; "))
}

// GetScopes keeps the gRPC code of a failed GET /v3/scopes, which
// scopeBuilder.List returns to the syncer to decide retries.
func TestGetScopes_ErrorStatusKeepsGrpcCode(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		code   codes.Code
	}{
		{http.StatusUnauthorized, `{"errors":[{"field":null,"message":"authorization required"}]}`, codes.Unauthenticated},
		{http.StatusForbidden, `{"errors":[{"message":"access forbidden","field":"null"}]}`, codes.PermissionDenied},
		{http.StatusNotFound, `{"errors":[{"field":null,"message":"not found"}]}`, codes.NotFound},
		{http.StatusTooManyRequests, `{"errors":[{"field":null,"message":"too many requests"}]}`, codes.Unavailable},
		{http.StatusInternalServerError, `{"message":"internal error"}`, codes.Unavailable},
	} {
		c := newTestClient(t, tc.status, tc.body)

		scopes, err := c.GetScopes(context.Background())

		require.Error(t, err, tc.status)
		require.Equal(t, tc.code, status.Code(err), tc.status)
		require.NotContains(t, err.Error(), "\n", "the error renders on one line")
		require.NotContains(t, err.Error(), "field: null", tc.status)
		require.NotContains(t, err.Error(), "scopes", "the caller names the request once")
		require.Empty(t, scopes, tc.status)
	}
}

// limitHandler answers every list request with an empty page and records the
// limit each path was requested with.
type limitHandler struct {
	limits map[string]string
}

func (h *limitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.limits[r.URL.Path] = r.URL.Query().Get("limit")
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/v3/subusers" {
		_, _ = w.Write([]byte(`[]`))
		return
	}
	_, _ = w.Write([]byte(`{"result":[]}`))
}

// TestListPageLimits proves teammate listings, parent and on behalf of a
// subuser, request 50 teammates per page and the other listings 500.
func TestListPageLimits(t *testing.T) {
	h := &limitHandler{limits: map[string]string{}}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
	c, err := NewClient(ctx, srv.URL, "test-api-key")
	require.NoError(t, err)

	_, _, err = c.GetTeammates(ctx, &pagination.Token{}, "")
	require.NoError(t, err)
	require.Equal(t, "50", h.limits["/v3/teammates"])
	delete(h.limits, "/v3/teammates")
	_, _, err = c.GetTeammates(ctx, &pagination.Token{}, "sub1")
	require.NoError(t, err)
	require.Equal(t, "50", h.limits["/v3/teammates"])

	_, _, err = c.GetSubusers(ctx, &pagination.Token{})
	require.NoError(t, err)
	_, _, err = c.GetPendingTeammates(ctx, &pagination.Token{})
	require.NoError(t, err)
	require.Equal(t, "500", h.limits["/v3/subusers"])
	require.Equal(t, "500", h.limits["/v3/teammates/pending"])
}
