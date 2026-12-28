package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/conductorone/baton-sendgrid/pkg/connector/models"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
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
	// contentType defaults to application/json.
	contentType string
	header      http.Header
}

func (h *errorSurfaceHandler) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	for k, v := range h.header {
		w.Header()[k] = v
	}
	contentType := h.contentType
	if contentType == "" {
		contentType = "application/json"
	}
	w.Header().Set("Content-Type", contentType)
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

	return newTestClientFor(t, &errorSurfaceHandler{status: status, body: body})
}

func newTestClientFor(t *testing.T, h *errorSurfaceHandler) *SendGridClient {
	t.Helper()

	srv := httptest.NewServer(h)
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
	require.Contains(t, err.Error(), "failed to unmarshal json response: invalid character")
}

// TestDoRequest_2xxEmptyBodyWithDecodeTarget_WrappedErrorNotSilentEmpty
// proves an empty 2xx body with a decode target is an error, so a read such as
// GetSpecificTeammate never returns an empty result for it.
func TestDoRequest_2xxEmptyBodyWithDecodeTarget_WrappedErrorNotSilentEmpty(t *testing.T) {
	c := newTestClient(t, http.StatusOK, "")

	var res models.ScopesResponse
	err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

	require.Error(t, err)
	require.Contains(t, err.Error(), "failed to unmarshal json response: unexpected end of JSON input")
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

// TestDoRequest_ErrorSurface proves what each failing status gives the caller
// through the real client: the gRPC code uhttp maps from the HTTP status, and
// the vendor's own words from either envelope or a plain text body.
func TestDoRequest_ErrorSurface(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      int
		body        string
		contentType string
		wantCode    codes.Code
		wantDetail  string
	}{
		{"401 flat", http.StatusUnauthorized, `{"message":"authorization required"}`, "", codes.Unauthenticated, "authorization required"},
		{"403 fielded", http.StatusForbidden, `{"errors":[{"field":"scopes","message":"access forbidden"}]}`, "", codes.PermissionDenied, "field: scopes, message: access forbidden"},
		{"404 fielded null field", http.StatusNotFound, `{"errors":[{"field":null,"message":"teammate does not exist"}]}`, "", codes.NotFound, "teammate does not exist"},
		{"429 flat", http.StatusTooManyRequests, `{"message":"too many requests"}`, "", codes.Unavailable, "too many requests"},
		{"503 fielded", http.StatusServiceUnavailable, `{"errors":[{"field":null,"message":"service unavailable"}]}`, "", codes.Unavailable, "service unavailable"},
		{"403 non-JSON body", http.StatusForbidden, "access denied by the edge", "text/plain", codes.PermissionDenied, "access denied by the edge"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClientFor(t, &errorSurfaceHandler{status: tc.status, body: tc.body, contentType: tc.contentType})

			var res models.ScopesResponse
			err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

			require.Error(t, err)
			require.Equal(t, tc.wantCode, status.Code(err))
			require.Contains(t, err.Error(), tc.wantDetail)
			require.NotContains(t, err.Error(), ".json")
		})
	}
}

// TestGetSubusers_ErrorBodyIsNotADecodeFailure proves a 401 reaches the caller
// with the vendor's message and no decode complaint. GetSubusers decodes into a
// slice, which SendGrid's error object cannot fill, so its decoder does fail.
func TestGetSubusers_ErrorBodyIsNotADecodeFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"fielded", `{"errors":[{"field":null,"message":"authorization required"}]}`},
		{"flat", `{"message":"authorization required"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, http.StatusUnauthorized, tc.body)

			subusers, _, err := c.GetSubusers(context.Background(), &pagination.Token{})

			require.Error(t, err)
			require.Equal(t, codes.Unauthenticated, status.Code(err))
			require.Contains(t, err.Error(), "authorization required")
			require.NotContains(t, err.Error(), "unmarshal")
			require.Empty(t, subusers)
		})
	}
}

// TestDoRequest_RateLimitDetail proves the rate-limit description the SDK
// reads from the vendor's headers reaches the caller on the status, which is
// what the syncer waits on before it retries.
func TestDoRequest_RateLimitDetail(t *testing.T) {
	resetAt := time.Now().Add(42 * time.Second).Unix()
	for _, tc := range []struct {
		name       string
		status     int
		header     http.Header
		wantStatus v2.RateLimitDescription_Status
		wantLimit  int64
	}{
		{
			name:   "429 with the vendor's counters",
			status: http.StatusTooManyRequests,
			header: http.Header{
				"X-Ratelimit-Limit":     {"600"},
				"X-Ratelimit-Remaining": {"0"},
				"X-Ratelimit-Reset":     {strconv.FormatInt(resetAt, 10)},
			},
			wantStatus: v2.RateLimitDescription_STATUS_OVERLIMIT,
			wantLimit:  600,
		},
		{
			name:       "503 with Retry-After",
			status:     http.StatusServiceUnavailable,
			header:     http.Header{"Retry-After": {"42"}},
			wantStatus: v2.RateLimitDescription_STATUS_UNSPECIFIED,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClientFor(t, &errorSurfaceHandler{status: tc.status, body: `{"message":"slow down"}`, header: tc.header})

			var res models.ScopesResponse
			err := c.doRequest(context.Background(), http.MethodGet, c.getUrl(ScopesEndpoint), &res, nil)

			require.Error(t, err)
			st, ok := status.FromError(err)
			require.True(t, ok)
			var rl *v2.RateLimitDescription
			for _, d := range st.Details() {
				if got, isRL := d.(*v2.RateLimitDescription); isRL {
					rl = got
				}
			}
			require.NotNil(t, rl, "the status carries no rate-limit description")
			require.Equal(t, tc.wantStatus, rl.GetStatus())
			require.Equal(t, tc.wantLimit, rl.GetLimit())
			require.Zero(t, rl.GetRemaining())
			require.WithinDuration(t, time.Unix(resetAt, 0), rl.GetResetAt().AsTime(), 5*time.Second)
			require.Contains(t, err.Error(), "slow down", "the vendor detail survives next to the description")
		})
	}
}

func TestCustomErr_ErrorRendering(t *testing.T) {
	require.Equal(t, "", CustomErr{}.Message())
	require.Equal(t, "flat only", CustomErr{FlatMessage: "flat only"}.Message())
	require.Equal(t, "unauthorized", CustomErr{Errors: []CustomErrField{{Message: "unauthorized"}}}.Message(), "an empty field is omitted")
	require.Equal(t, "access forbidden", CustomErr{Errors: []CustomErrField{{Field: "null", Message: "access forbidden"}}}.Message(), `a "null" field is omitted`)
	require.Equal(t,
		"field: a, message: one; field: b, message: two",
		CustomErr{Errors: []CustomErrField{{Field: "a", Message: "one"}, {Field: "b", Message: "two"}}}.Message())
	require.True(t, strings.Contains(CustomErr{FlatMessage: "m", Errors: []CustomErrField{{Field: "f", Message: "g"}}}.Message(), "; "))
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
		require.Len(t, strings.Split(err.Error(), "\n"), 2, "the status line and the vendor detail, nothing else")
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

// TestListPageLimits proves every listing, teammates included (parent and on
// behalf of a subuser), requests 500 items per page.
func TestListPageLimits(t *testing.T) {
	h := &limitHandler{limits: map[string]string{}}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	ctx := ctxzap.ToContext(context.Background(), zap.NewNop())
	c, err := NewClient(ctx, srv.URL, "test-api-key")
	require.NoError(t, err)

	_, _, err = c.GetTeammates(ctx, &pagination.Token{}, "")
	require.NoError(t, err)
	require.Equal(t, "500", h.limits["/v3/teammates"])
	delete(h.limits, "/v3/teammates")
	_, _, err = c.GetTeammates(ctx, &pagination.Token{}, "sub1")
	require.NoError(t, err)
	require.Equal(t, "500", h.limits["/v3/teammates"])

	_, _, err = c.GetSubusers(ctx, &pagination.Token{})
	require.NoError(t, err)
	_, _, err = c.GetPendingTeammates(ctx, &pagination.Token{})
	require.NoError(t, err)
	require.Equal(t, "500", h.limits["/v3/subusers"])
	require.Equal(t, "500", h.limits["/v3/teammates/pending"])

	_, _, err = c.GetTeammatesSubAccess(ctx, "alice", &pagination.Token{}, "")
	require.NoError(t, err)
	require.Equal(t, "500", h.limits["/v3/teammates/alice/subuser_access"])
}
