package connector

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/conductorone/baton-sendgrid/pkg/config"
	sgclient "github.com/conductorone/baton-sendgrid/pkg/connector/client"

	v2 "github.com/conductorone/baton-sdk/pb/c1/connector/v2"
	batonv1 "github.com/conductorone/baton-sdk/pb/c1/connectorapi/baton/v1"
	"github.com/conductorone/baton-sdk/pkg/cli"
	"github.com/conductorone/baton-sdk/pkg/connectorbuilder"
	"github.com/conductorone/baton-sdk/pkg/dotc1z"
	"github.com/conductorone/baton-sdk/pkg/session"
	sdkSync "github.com/conductorone/baton-sdk/pkg/sync"
	"github.com/grpc-ecosystem/go-grpc-middleware/logging/zap/ctxzap"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// fakeSendGrid is an httptest SendGrid API for full syncs. Subuser IDs are
// their 1-based position in subusers. List endpoints honour limit and offset.
type fakeSendGrid struct {
	scopes         []string
	parent         []string
	subusers       []string
	subTeammates   map[string][]string // subuser -> teammates listed on its behalf
	teammateScopes map[string][]string // "on-behalf-of/username" -> scopes; missing is a 404
	// delay sleeps before answering a request line with this prefix.
	delay map[string]time.Duration
	// hook, when set, may answer a request line with an error status.
	hook func(line string) (int, http.Header)

	mu       sync.Mutex
	requests []string
}

func (a *fakeSendGrid) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	obo := r.Header.Get(sgclient.OnBehalfOfHeaderName)
	line := r.Method + " " + r.URL.Path
	if obo != "" {
		line += " obo=" + obo
	}
	a.mu.Lock()
	a.requests = append(a.requests, line)
	var wait time.Duration
	for prefix, d := range a.delay {
		if strings.HasPrefix(line, prefix) {
			wait = d
		}
	}
	code, header := 0, http.Header(nil)
	if a.hook != nil {
		code, header = a.hook(line)
	}
	a.mu.Unlock()
	time.Sleep(wait)

	w.Header().Set("Content-Type", "application/json")
	if code != 0 {
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(code)
		_, _ = w.Write([]byte(`{"errors":[{"field":null,"message":"failed"}]}`))
		return
	}
	write := func(v any) {
		_ = json.NewEncoder(w).Encode(v)
	}
	page := func(items []string) []string {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if offset >= len(items) {
			return nil
		}
		return items[offset:min(offset+limit, len(items))]
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	switch {
	case path == "v3/scopes":
		write(map[string]any{"scopes": a.scopes})
	case path == "v3/subusers":
		rv := []map[string]any{}
		for _, username := range page(a.subusers) {
			rv = append(rv, map[string]any{"id": a.subuserID(username), "username": username, "email": username + "@example.com"})
		}
		write(rv)
	case path == "v3/teammates/pending":
		write(map[string]any{"result": []any{}})
	case path == "v3/teammates":
		list := a.parent
		if obo != "" {
			list = a.subTeammates[obo]
		}
		rv := []map[string]any{}
		for _, username := range page(list) {
			rv = append(rv, map[string]any{"username": username, "email": username + "@example.com"})
		}
		write(map[string]any{"result": rv})
	case strings.HasSuffix(path, "/subuser_access"):
		write(map[string]any{"subuser_access": []any{}, "_metadata": map[string]any{}})
	case strings.HasPrefix(path, "v3/teammates/"):
		username := strings.TrimPrefix(path, "v3/teammates/")
		scopes, ok := a.teammateScopes[obo+"/"+username]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errors":[{"field":null,"message":"teammate does not exist"}]}`))
			return
		}
		write(map[string]any{"username": username, "scopes": scopes})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (a *fakeSendGrid) subuserID(username string) int {
	for i, su := range a.subusers {
		if su == username {
			return i + 1
		}
	}
	return 0
}

// requestCount returns how many requests had this request line.
func (a *fakeSendGrid) requestCount(line string) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for _, r := range a.requests {
		if r == line {
			n++
		}
	}
	return n
}

// connectorClient is a types.ConnectorClient over one gRPC connection.
type connectorClient struct {
	v2.ResourceTypesServiceClient
	v2.ResourcesServiceClient
	v2.EntitlementsServiceClient
	v2.GrantsServiceClient
	v2.ConnectorServiceClient
	v2.AssetServiceClient
	v2.GrantManagerServiceClient
	v2.ResourceManagerServiceClient
	v2.ResourceDeleterServiceClient
	v2.AccountManagerServiceClient
	v2.CredentialManagerServiceClient
	v2.EventServiceClient
	v2.TicketsServiceClient
	v2.ActionServiceClient
	v2.ResourceGetterServiceClient
}

// warnCore records the Warn and higher entries the sync logs.
type warnCore struct {
	mu      *sync.Mutex
	entries *[]string
	fields  []zapcore.Field
}

func (c warnCore) Enabled(l zapcore.Level) bool { return l >= zapcore.WarnLevel }

func (c warnCore) With(fields []zapcore.Field) zapcore.Core {
	c.fields = append(append([]zapcore.Field{}, c.fields...), fields...)
	return c
}

func (c warnCore) Check(e zapcore.Entry, ce *zapcore.CheckedEntry) *zapcore.CheckedEntry {
	if c.Enabled(e.Level) {
		return ce.AddCore(e, c)
	}
	return ce
}

func (c warnCore) Write(e zapcore.Entry, fields []zapcore.Field) error {
	enc := zapcore.NewMapObjectEncoder()
	for _, f := range append(append([]zapcore.Field{}, c.fields...), fields...) {
		f.AddTo(enc)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	*c.entries = append(*c.entries, fmt.Sprintf("%s %s %v", e.Level, e.Message, enc.Fields))
	return nil
}

func (c warnCore) Sync() error { return nil }

type syncResult struct {
	err          error
	resources    map[string][]*v2.Resource // resource type -> stored resources
	entitlements map[string]bool           // stored entitlement IDs
	grants       []*v2.Grant
	warnings     []string
}

// realSync runs a full sync of the connector against api with the SDK syncer,
// over loopback gRPC with the SDK's session server as the CLI wires them, and
// reads back the c1z. syncTypes is the sync resource-type filter (nil syncs
// every type).
func realSync(t *testing.T, api http.Handler, workers int, syncTypes []string) *syncResult {
	t.Helper()

	var mu sync.Mutex
	var warnings []string
	ctx, cancel := context.WithTimeout(ctxzap.ToContext(context.Background(), zap.New(warnCore{mu: &mu, entries: &warnings})), 2*time.Minute)
	defer cancel()

	srv := httptest.NewServer(api)
	defer srv.Close()
	cb, _, err := NewLambdaConnector(ctx, &config.Sendgrid{SendgridApiKey: "test-api-key", BaseUrl: srv.URL}, &cli.ConnectorOpts{SyncResourceTypeIDs: syncTypes})
	require.NoError(t, err)

	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()

	gs := grpc.NewServer()
	sessions := session.NewGRPCSessionServer()
	batonv1.RegisterBatonSessionServiceServer(gs, sessions)
	ss, err := session.NewGRPCSessionStore(ctx, batonv1.NewBatonSessionServiceClient(conn))
	require.NoError(t, err)
	cs, err := connectorbuilder.NewConnector(ctx, cb, connectorbuilder.WithSessionStore(ss))
	require.NoError(t, err)
	v2.RegisterResourceTypesServiceServer(gs, cs)
	v2.RegisterResourcesServiceServer(gs, cs)
	v2.RegisterEntitlementsServiceServer(gs, cs)
	v2.RegisterGrantsServiceServer(gs, cs)
	v2.RegisterConnectorServiceServer(gs, cs)
	v2.RegisterAssetServiceServer(gs, cs)
	v2.RegisterGrantManagerServiceServer(gs, cs)
	v2.RegisterResourceManagerServiceServer(gs, cs)
	v2.RegisterResourceDeleterServiceServer(gs, cs)
	v2.RegisterAccountManagerServiceServer(gs, cs)
	v2.RegisterCredentialManagerServiceServer(gs, cs)
	v2.RegisterEventServiceServer(gs, cs)
	v2.RegisterTicketsServiceServer(gs, cs)
	v2.RegisterActionServiceServer(gs, cs)
	v2.RegisterResourceGetterServiceServer(gs, cs)
	go func() { _ = gs.Serve(lis) }()
	defer gs.Stop()

	cc := &connectorClient{
		ResourceTypesServiceClient:     v2.NewResourceTypesServiceClient(conn),
		ResourcesServiceClient:         v2.NewResourcesServiceClient(conn),
		EntitlementsServiceClient:      v2.NewEntitlementsServiceClient(conn),
		GrantsServiceClient:            v2.NewGrantsServiceClient(conn),
		ConnectorServiceClient:         v2.NewConnectorServiceClient(conn),
		AssetServiceClient:             v2.NewAssetServiceClient(conn),
		GrantManagerServiceClient:      v2.NewGrantManagerServiceClient(conn),
		ResourceManagerServiceClient:   v2.NewResourceManagerServiceClient(conn),
		ResourceDeleterServiceClient:   v2.NewResourceDeleterServiceClient(conn),
		AccountManagerServiceClient:    v2.NewAccountManagerServiceClient(conn),
		CredentialManagerServiceClient: v2.NewCredentialManagerServiceClient(conn),
		EventServiceClient:             v2.NewEventServiceClient(conn),
		TicketsServiceClient:           v2.NewTicketsServiceClient(conn),
		ActionServiceClient:            v2.NewActionServiceClient(conn),
		ResourceGetterServiceClient:    v2.NewResourceGetterServiceClient(conn),
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "sync.c1z")
	opts := []sdkSync.SyncOpt{
		sdkSync.WithC1ZPath(path),
		sdkSync.WithTmpDir(dir),
		sdkSync.WithWorkerCount(workers),
		sdkSync.WithSessionStoreBinder(sessions),
		sdkSync.WithSyncResourceTypes(syncTypes),
	}
	syncer, err := sdkSync.NewSyncer(ctx, cc, opts...)
	require.NoError(t, err)
	rv := &syncResult{err: syncer.Sync(ctx)}
	require.NoError(t, syncer.Close(ctx))

	mu.Lock()
	rv.warnings = append(rv.warnings, warnings...)
	mu.Unlock()
	if rv.err != nil {
		return rv
	}

	store, err := dotc1z.NewStore(ctx, path, dotc1z.WithReadOnly(true), dotc1z.WithTmpDir(dir))
	require.NoError(t, err)
	defer store.Close(ctx)

	rv.resources = make(map[string][]*v2.Resource)
	for token := ""; ; {
		resp, err := store.ListResources(ctx, v2.ResourcesServiceListResourcesRequest_builder{PageToken: token}.Build())
		require.NoError(t, err)
		for _, r := range resp.GetList() {
			rv.resources[r.GetId().GetResourceType()] = append(rv.resources[r.GetId().GetResourceType()], r)
		}
		if token = resp.GetNextPageToken(); token == "" {
			break
		}
	}
	rv.entitlements = make(map[string]bool)
	for token := ""; ; {
		resp, err := store.ListEntitlements(ctx, v2.EntitlementsServiceListEntitlementsRequest_builder{PageToken: token}.Build())
		require.NoError(t, err)
		for _, e := range resp.GetList() {
			rv.entitlements[e.GetId()] = true
		}
		if token = resp.GetNextPageToken(); token == "" {
			break
		}
	}
	for token := ""; ; {
		resp, err := store.ListGrants(ctx, v2.GrantsServiceListGrantsRequest_builder{PageToken: token}.Build())
		require.NoError(t, err)
		rv.grants = append(rv.grants, resp.GetList()...)
		if token = resp.GetNextPageToken(); token == "" {
			break
		}
	}
	return rv
}

func (r *syncResult) resourceIDs(resourceType string) []string {
	var rv []string
	for _, res := range r.resources[resourceType] {
		rv = append(rv, res.GetId().GetResource())
	}
	return rv
}

// scopeGrant returns the stored grant of scope to teammate, or nil.
func (r *syncResult) scopeGrant(scope, teammate string) *v2.Grant {
	for _, g := range r.grants {
		e := g.GetEntitlement().GetResource().GetId()
		if e.GetResourceType() == scopeResourceType.Id && e.GetResource() == scope && g.GetPrincipal().GetId().GetResource() == teammate {
			return g
		}
	}
	return nil
}

// danglingGrants returns the grants whose entitlement is not stored.
func (r *syncResult) danglingGrants() []string {
	var rv []string
	for _, g := range r.grants {
		if !r.entitlements[g.GetEntitlement().GetId()] {
			rv = append(rv, g.GetEntitlement().GetId()+" -> "+g.GetPrincipal().GetId().GetResource())
		}
	}
	return rv
}
