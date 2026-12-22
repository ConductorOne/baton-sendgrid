package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/conductorone/baton-sdk/pkg/pagination"
	"github.com/conductorone/baton-sdk/pkg/uhttp"
	"github.com/conductorone/baton-sendgrid/pkg/connector/models"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
)

// Username and OnBehalfOf are distinct string types so adjacent
// same-purpose parameters (a teammate's username vs. the subuser to act
// on behalf of) can't be silently swapped at a call site — the compiler
// rejects passing one where the other is expected.
type Username string
type OnBehalfOf string

var (
	ErrApiKeyIsEmpty          = errors.New("baton-sendgrid: api key is empty")
	ErrInvalidPaginationToken = errors.New("baton-sendgrid: invalid pagination token")
)

var (
	SendGridBaseUrl      = "https://api.sendgrid.com/"
	SendGridEUBaseUrl    = "https://api.eu.sendgrid.com/"
	AuthHeaderName       = "Authorization"
	OnBehalfOfHeaderName = "on-behalf-of"

	RetrieveAllTeammatesEndpoint     = "v3/teammates"
	InviteTeammateEndpoint           = "v3/teammates"
	DeleteTeammateEndpoint           = "v3/teammates"
	SpecificTeammateEndpoint         = "v3/teammates/%s"
	PendingTeammateEndpoint          = "v3/teammates/pending"
	TeammateSubuserAccessEndpoint    = "v3/teammates/%s/subuser_access"
	TeammateUpdatePermissionEndpoint = "/v3/teammates/%s"

	SubusersEndpoint              = "v3/subusers"
	SpecificSubusersEndpoint      = "v3/subusers/%s"
	SubusersWebsiteAccessEndpoint = "v3/subusers/%s/website_access"

	ScopesEndpoint = "v3/scopes"
)

type CustomErrField struct {
	Message string `json:"message"`
	Field   string `json:"field"`
}

func (c CustomErrField) Error() string {
	// SendGrid sends "field": null, and on some 403s the string "null".
	if c.Field == "" || c.Field == "null" {
		return c.Message
	}
	return fmt.Sprintf("field: %s, message: %s", c.Field, c.Message)
}

// CustomErr binds both error envelopes the SendGrid API returns: the fielded
// {"errors":[...]} array and the flat {"message": "..."}.
type CustomErr struct {
	Message string           `json:"message"` // flat envelope: {"message": "..."}
	Errors  []CustomErrField `json:"errors"`
}

// Error renders the vendor detail as one line: the flat message first (when
// present), then each fielded entry. It is "" when neither is set.
func (c CustomErr) Error() string {
	msgs := make([]string, 0, len(c.Errors)+1)
	if c.Message != "" {
		msgs = append(msgs, c.Message)
	}
	for _, e := range c.Errors {
		msgs = append(msgs, e.Error())
	}
	return strings.Join(msgs, "; ")
}

// teammatePageLimit is the page size of teammate listings. The teammate List
// reads each teammate it emits, so this bounds the reads in one List call.
const teammatePageLimit = 50

// SendGridClient is a client for the SendGrid API.
type SendGridClient struct {
	httpClient *uhttp.BaseHttpClient
	baseUrl    *url.URL
	apiKey     string
	pageLimit  int
}

func NewClient(ctx context.Context, baseUrl, apiKey string) (*SendGridClient, error) {
	parseBaseUrl, err := url.Parse(baseUrl)
	if err != nil {
		return nil, err
	}

	if apiKey == "" {
		return nil, ErrApiKeyIsEmpty
	}

	httpClient, err := uhttp.NewClient(ctx, uhttp.WithLogger(true, ctxzap.Extract(ctx)))
	if err != nil {
		return nil, err
	}

	uhtppClient, err := uhttp.NewBaseHttpClientWithContext(ctx, httpClient, uhttp.WithCacheKeyHeaders(OnBehalfOfHeaderName))
	if err != nil {
		return nil, err
	}

	return &SendGridClient{
		httpClient: uhtppClient,
		baseUrl:    parseBaseUrl,
		apiKey:     apiKey,
		pageLimit:  500,
	}, nil
}

// InviteTeammate Invite a teammate.
// https://www.twilio.com/docs/sendgrid/api-reference/teammates/invite-teammate
func (h *SendGridClient) InviteTeammate(ctx context.Context, email string, scopes []string, isAdmin bool) (*models.TeammateInvitation, error) {
	uri := h.getUrl(InviteTeammateEndpoint)
	var response models.TeammateInvitation

	bodyPost := struct {
		Email   string   `json:"email"`
		Scopes  []string `json:"scopes"`
		IsAdmin bool     `json:"is_admin"`
	}{
		Email:   email,
		Scopes:  scopes,
		IsAdmin: isAdmin,
	}

	err := h.doRequest(ctx, http.MethodPost, uri, &response, bodyPost)
	if err != nil {
		return nil, err
	}

	return &response, nil
}

// https://www.twilio.com/docs/sendgrid/api-reference/teammates/delete-teammate
// onBehalfOf, when non-empty, scopes the delete to a sub-account-local teammate
// (i.e. one that only exists inside that subuser). Pass "" for parent-scope teammates.
func (h *SendGridClient) DeleteTeammate(ctx context.Context, username Username, onBehalfOf OnBehalfOf) error {
	uri := h.getUrl(DeleteTeammateEndpoint).JoinPath(string(username))

	return h.doRequest(ctx, http.MethodDelete, uri, nil, nil, onBehalfOfOpts(onBehalfOf)...)
}

// GetSpecificTeammate Retrieve a specific teammate with scopes.
// onBehalfOf, when non-empty, scopes the lookup to a subuser. Pass "" to look up
// the teammate at parent scope. A NotFound error (HTTP 404) means the teammate
// does not exist at that scope. The response is http-cached, so this is for
// read-only callers (sync); reads whose result feeds a write must use
// GetSpecificTeammateNoCache.
func (h *SendGridClient) GetSpecificTeammate(ctx context.Context, username Username, onBehalfOf OnBehalfOf) (*models.TeammateScope, error) {
	return h.getSpecificTeammate(ctx, username, onBehalfOf)
}

// GetSpecificTeammateNoCache is GetSpecificTeammate with the http cache
// bypassed, for the read half of the read-modify-write in scope Grant/Revoke.
// SetTeammateScopes replaces a teammate's entire scope list, so that read must
// see the live list: uhttp caches GETs for an hour, never invalidates them on a
// write, and only clears caches at end-of-sync — so a cached read would let
// back-to-back provisioning tasks on the same teammate each build their new
// scope list from a pre-write snapshot, silently dropping whatever the previous
// task granted.
func (h *SendGridClient) GetSpecificTeammateNoCache(ctx context.Context, username Username, onBehalfOf OnBehalfOf) (*models.TeammateScope, error) {
	return h.getSpecificTeammate(ctx, username, onBehalfOf, uhttp.WithNoCache())
}

func (h *SendGridClient) getSpecificTeammate(
	ctx context.Context,
	username Username,
	onBehalfOf OnBehalfOf,
	extraOpts ...uhttp.RequestOption,
) (*models.TeammateScope, error) {
	uri := h.getUrl(fmt.Sprintf(SpecificTeammateEndpoint, username))
	var requestResponse models.TeammateScope

	err := h.doRequest(
		ctx,
		http.MethodGet,
		uri,
		&requestResponse,
		nil,
		append(onBehalfOfOpts(onBehalfOf), extraOpts...)...,
	)
	if err != nil {
		return nil, err
	}

	return &requestResponse, nil
}

// GetTeammates List All Teammates.
// https://www.twilio.com/docs/sendgrid/api-reference/teammates/retrieve-all-teammates
// onBehalfOf, when non-empty, requests the teammates visible to that subuser
// (a mix of global admins and sub-account-local teammates) instead of the
// parent-scope list.
func (h *SendGridClient) GetTeammates(ctx context.Context, pToken *pagination.Token, onBehalfOf OnBehalfOf) ([]*models.Teammate, string, error) {
	var response models.CommonResponse[[]*models.Teammate]

	offset, err := getTokenValue(pToken)
	if err != nil {
		return nil, "", err
	}

	uri := h.getUrl(RetrieveAllTeammatesEndpoint)
	query := uri.Query()
	query.Add("limit", fmt.Sprintf("%d", teammatePageLimit))
	query.Add("offset", fmt.Sprintf("%d", offset))

	uri.RawQuery = query.Encode()

	err = h.doRequest(
		ctx,
		http.MethodGet,
		uri,
		&response,
		nil,
		onBehalfOfOpts(onBehalfOf)...,
	)
	if err != nil {
		return nil, "", err
	}

	return response.Result, nextTokenPage(offset, len(response.Result)), nil
}

// onBehalfOf, when non-empty, scopes the lookup to that subuser.
func (h *SendGridClient) GetTeammatesSubAccess(ctx context.Context, username Username, pToken *pagination.Token, onBehalfOf OnBehalfOf) ([]*models.TeammateSubuser, string, error) {
	var response models.TeammateSubuserResponse

	uri := h.getUrl(fmt.Sprintf(TeammateSubuserAccessEndpoint, username))
	query := uri.Query()
	query.Add("limit", fmt.Sprintf("%d", h.pageLimit))

	if pToken.Token != "" {
		id, err := strconv.Atoi(pToken.Token)
		if err != nil {
			return nil, "", err
		}

		query.Add("after_subuser_id", fmt.Sprintf("%d", id))
	}

	uri.RawQuery = query.Encode()

	err := h.doRequest(
		ctx,
		http.MethodGet,
		uri,
		&response,
		nil,
		onBehalfOfOpts(onBehalfOf)...,
	)
	if err != nil {
		return nil, "", err
	}

	nextToken := ""

	if response.Metadata.NextParams.AfterSubuserId != 0 {
		nextToken = strconv.Itoa(response.Metadata.NextParams.AfterSubuserId)
	}

	return response.SubuserAccess, nextToken, nil
}

// GetPendingTeammates List All Pending Teammates.
// https://www.twilio.com/docs/sendgrid/api-reference/teammates/retrieve-all-pending-teammates
func (h *SendGridClient) GetPendingTeammates(ctx context.Context, pToken *pagination.Token) ([]*models.TeammateInvitation, string, error) {
	var response models.CommonResponse[[]*models.TeammateInvitation]

	offset, err := getTokenValue(pToken)
	if err != nil {
		return nil, "", err
	}

	uri := h.getUrl(PendingTeammateEndpoint)
	query := uri.Query()
	query.Add("limit", fmt.Sprintf("%d", h.pageLimit))
	query.Add("offset", fmt.Sprintf("%d", offset))
	uri.RawQuery = query.Encode()

	err = h.doRequest(ctx, http.MethodGet, uri, &response, nil)
	if err != nil {
		return nil, "", err
	}

	return response.Result, nextTokenPage(offset, len(response.Result)), nil
}

// GetScopes returns the permission scopes assigned to the authenticating API
// key. The response is a single unpaginated {"scopes": [string]} object.
// https://www.twilio.com/docs/sendgrid/api-reference/api-key-permissions/retrieve-a-list-of-scopes-for-which-this-user-has-access
func (h *SendGridClient) GetScopes(ctx context.Context) ([]string, error) {
	var res models.ScopesResponse
	err := h.doRequest(ctx, http.MethodGet, h.getUrl(ScopesEndpoint), &res, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get scopes: %w", err)
	}
	return res.Scopes, nil
}

// DeletePendingTeammate Delete a pending teammate invitation.
// https://www.twilio.com/docs/sendgrid/api-reference/teammates/delete-pending-teammate
func (h *SendGridClient) DeletePendingTeammate(ctx context.Context, token string) error {
	uri := h.getUrl(PendingTeammateEndpoint).JoinPath(token)

	return h.doRequest(ctx, http.MethodDelete, uri, nil, nil)
}

// GetSubusers List All Subusers.
// https://www.twilio.com/docs/sendgrid/api-reference/subusers-api/list-all-subusers
func (h *SendGridClient) GetSubusers(ctx context.Context, pToken *pagination.Token) ([]models.Subuser, string, error) {
	response := make([]models.Subuser, 0)

	offset, err := getTokenValue(pToken)
	if err != nil {
		return nil, "", err
	}

	uri := h.getUrl(SubusersEndpoint)
	query := uri.Query()
	query.Add("limit", fmt.Sprintf("%d", h.pageLimit))
	query.Add("offset", fmt.Sprintf("%d", offset))
	uri.RawQuery = query.Encode()

	err = h.doRequest(ctx, http.MethodGet, uri, &response, nil)
	if err != nil {
		return nil, "", err
	}

	return response, nextTokenPage(offset, len(response)), nil
}

// CreateSubuser Create a Subuser.
// https://www.twilio.com/docs/sendgrid/api-reference/subusers-api/create-subuser
func (h *SendGridClient) CreateSubuser(ctx context.Context, subuser models.SubuserCreate) error {
	uri := h.getUrl(SubusersEndpoint)

	return h.doRequest(ctx, http.MethodPost, uri, nil, subuser)
}

// GetSubuserUsernameByID resolves a subuser's username from its numeric ID.
// SendGrid's Subusers API has no id-based lookup, only by username, so this
// scans paginated GetSubusers results. Callers that need this repeatedly for
// the same subuser (e.g. across List() pages) should cache the result
// themselves — see teammateBuilder's use of the session store.
func (h *SendGridClient) GetSubuserUsernameByID(ctx context.Context, subuserID string) (string, error) {
	token := &pagination.Token{}
	for {
		subusers, next, err := h.GetSubusers(ctx, token)
		if err != nil {
			return "", fmt.Errorf("baton-sendgrid: failed to list subusers while resolving subuser id %s: %w", subuserID, err)
		}

		for _, su := range subusers {
			if strconv.Itoa(su.Id) == subuserID {
				return su.Username, nil
			}
		}

		if next == "" || len(subusers) == 0 {
			break
		}
		token = &pagination.Token{Token: next}
	}

	return "", fmt.Errorf("baton-sendgrid: subuser with id %s not found", subuserID)
}

// DeleteSubuser Delete a Subuser.
// https://www.twilio.com/docs/sendgrid/api-reference/subusers-api/delete-a-subuser
func (h *SendGridClient) DeleteSubuser(ctx context.Context, username string) error {
	uri := h.getUrl(fmt.Sprintf(SpecificSubusersEndpoint, username))

	return h.doRequest(ctx, http.MethodDelete, uri, nil, nil)
}

// SetSubuserDisabled SetSubuserAccess Set Subuser Access.
// https://www.twilio.com/docs/sendgrid/api-reference/subusers-api/enabledisable-website-access-to-a-subuser
func (h *SendGridClient) SetSubuserDisabled(ctx context.Context, username string, disabled bool) error {
	uri := h.getUrl(fmt.Sprintf(SubusersWebsiteAccessEndpoint, username))

	body := struct {
		Disabled bool `json:"disabled"`
	}{
		Disabled: disabled,
	}

	return h.doRequest(ctx, http.MethodPatch, uri, nil, body)
}

// SetTeammateScopes
// https://www.twilio.com/docs/sendgrid/api-reference/teammates/update-teammates-permissions
// onBehalfOf, when non-empty, scopes the update to a sub-account-local teammate.
func (h *SendGridClient) SetTeammateScopes(ctx context.Context, username Username, scopes []string, isAdmin bool, onBehalfOf OnBehalfOf) error {
	uri := h.getUrl(fmt.Sprintf(TeammateUpdatePermissionEndpoint, username))

	body := struct {
		Scopes  []string `json:"scopes"`
		IsAdmin bool     `json:"is_admin"`
	}{
		Scopes:  scopes,
		IsAdmin: isAdmin,
	}

	return h.doRequest(ctx, http.MethodPatch, uri, nil, body, onBehalfOfOpts(onBehalfOf)...)
}

// Helpers

func (h *SendGridClient) getUrl(endPoint string) *url.URL {
	return h.baseUrl.JoinPath(endPoint)
}

func nextTokenPage(offset, count int) string {
	return strconv.Itoa(offset + count)
}

func getTokenValue(pToken *pagination.Token) (int, error) {
	token := pToken.Token
	if token == "" {
		token = "0"
	}

	value, err := strconv.Atoi(token)
	if err != nil {
		return 0, ErrInvalidPaginationToken
	}

	return value, nil
}

// onBehalfOfOpts scopes a request to a subuser when onBehalfOf is set. The
// on-behalf-of header is folded into the cache key via WithCacheKeyHeaders on
// the client, so parent- and subuser-scoped responses stay distinct in the cache.
func onBehalfOfOpts(onBehalfOf OnBehalfOf) []uhttp.RequestOption {
	if onBehalfOf == "" {
		return nil
	}
	return []uhttp.RequestOption{uhttp.WithHeader(OnBehalfOfHeaderName, string(onBehalfOf))}
}

func (h *SendGridClient) doRequest(
	ctx context.Context,
	method string,
	urlAddress *url.URL,
	res interface{},
	body interface{},
	extraOpts ...uhttp.RequestOption,
) error {
	var (
		resp *http.Response
		err  error
	)

	reqOpts := []uhttp.RequestOption{
		uhttp.WithHeader(AuthHeaderName, fmt.Sprintf("Bearer %s", h.apiKey)),
		uhttp.WithJSONBody(body),
	}
	reqOpts = append(reqOpts, extraOpts...)

	req, err := h.httpClient.NewRequest(
		ctx,
		method,
		urlAddress,
		reqOpts...,
	)
	if err != nil {
		return err
	}

	resp, err = h.httpClient.Do(req)
	if resp != nil {
		defer resp.Body.Close()
	}

	if resp == nil {
		return err
	}

	// uhttp.BaseHttpClient.Do re-buffers the body, so it can be read here on
	// every status. No DoOption is passed: WithResponse would decode error
	// bodies into res and drop decode errors on non-2xx responses.
	respBody, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		return withDetail(err, fmt.Errorf("reading response body: %w", readErr))
	}

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if res != nil && len(respBody) == 0 {
			// An empty body where JSON is expected is an error, never an
			// empty result that would read as "no teammates" or "no scopes".
			return withDetail(err, errors.New("empty response body where JSON was expected"))
		}
		// Callers that expect no response body pass a nil res; decoding into
		// nil fails on any body, so it is skipped.
		if res != nil {
			if unmarshalErr := json.Unmarshal(respBody, res); unmarshalErr != nil {
				return withDetail(err, fmt.Errorf("decoding response into %T: %w", res, unmarshalErr))
			}
		}
		if err != nil {
			return err
		}
		return nil
	}

	// err already carries the gRPC code uhttp maps from the HTTP status
	// (uhttp.GrpcCodeFromHTTPStatus): append the vendor detail to it rather
	// than replacing it, so callers can check status.Code(err). An unparseable
	// error body only loses the detail.
	var cErr CustomErr
	_ = json.Unmarshal(respBody, &cErr)
	if s := cErr.Error(); s != "" {
		return withDetail(err, errors.New(s))
	}
	return err
}

// withDetail appends detail to err on one line. err stays wrapped, so
// status.Code still reads its gRPC code; a nil err yields detail alone.
func withDetail(err error, detail error) error {
	if err == nil {
		return detail
	}
	return fmt.Errorf("%w: %w", err, detail)
}
