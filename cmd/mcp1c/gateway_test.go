package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway"
	"github.com/blessed2k/1C-WORKFLOW/internal/gateway/gatewaytest"
)

var gatewayTestKey = []byte("gateway-test-key-gateway-test-key-0123")

// fakeJWTPublication plays a 1C publication of the connector with
// accessTokenAuthentication. A request without a valid token of the gateway is
// refused with 402, as the publication of step 1 of TL-000476 answered a token
// with a foreign key, a foreign audience or past its expiry; an accepted one is
// answered as the user named in sub.
type fakeJWTPublication struct {
	server *httptest.Server
	mu     sync.Mutex
	subs   []string // sub of every accepted request, in order
	denied int
	basic  int // requests that carried Basic auth
	// noToken are users 1C does not know as token users: refused with 500, as
	// 1C refuses a user without token authentication.
	noToken map[string]bool
}

func newFakeJWTPublication(t *testing.T) *fakeJWTPublication {
	t.Helper()
	p := &fakeJWTPublication{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := r.BasicAuth(); ok {
			p.mu.Lock()
			p.basic++
			p.mu.Unlock()
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		claims, err := gatewaytest.Verify(token, gatewayTestKey, gateway.DefaultIssuer, gateway.DefaultAudience, time.Now())
		if !ok || err != nil {
			p.mu.Lock()
			p.denied++
			p.mu.Unlock()
			http.Error(w, "token refused", http.StatusPaymentRequired)
			return
		}
		sub, _ := claims["sub"].(string)
		p.mu.Lock()
		refused := p.noToken[sub]
		if !refused {
			p.subs = append(p.subs, sub)
		}
		p.mu.Unlock()
		if refused {
			http.Error(w, "Идентификация пользователя в информационной базе не выполнена.", http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/hs/mcp-1c/configuration":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "Бухгалтерия", "synonym": "Бухгалтерия"})
		case "/hs/mcp-1c/metadata":
			_ = json.NewEncoder(w).Encode(map[string][]string{"Справочники": {"Склады для " + sub}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeJWTPublication) seen() (subs []string, denied, basic int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.subs...), p.denied, p.basic
}

// staticVerifier accepts the tokens of users (token -> 1C user name).
func staticVerifier(users map[string]string) auth.TokenVerifier {
	return func(_ context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		user, ok := users[token]
		if !ok {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: user, Expiration: time.Now().Add(time.Hour)}, nil
	}
}

// bearerTransport adds the token of the gateway user to every MCP request.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if b.token != "" {
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// hostileOptions are process options that, honoured, would send calls past the
// JWT: the write profile, a bases file and a password of the process.
func hostileOptions() options {
	return options{toolsProfile: profileWrite, basesFile: "bases.json", user: "Администратор", password: "не должен уйти"}
}

// startGateway serves the gateway over base with the users of verify.
func startGateway(t *testing.T, opts options, baseURL string, signer *gateway.Signer, verify auth.TokenVerifier) string {
	t.Helper()
	g := newGatewayServers(opts, baseConfig{Name: "Тестовая база", URL: baseURL, User: "чужой", Password: "не должен уйти"}, signer)
	t.Cleanup(func() { _ = g.Close() })
	srv := httptest.NewServer(gatewayMCPHandler(g, verify, nil))
	t.Cleanup(srv.Close)
	return srv.URL
}

// gatewayFixture is a fake publication and a gateway over it whose users are
// users (token -> 1C user name).
func gatewayFixture(t *testing.T, opts options, users map[string]string) (*fakeJWTPublication, string) {
	t.Helper()
	pub := newFakeJWTPublication(t)
	signer, err := gateway.NewSigner(gatewayTestKey, gateway.DefaultIssuer, gateway.DefaultAudience, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	return pub, startGateway(t, opts, pub.server.URL+"/hs/mcp-1c", signer, staticVerifier(users))
}

func connectGateway(t *testing.T, ctx context.Context, url, token string) *mcp.ClientSession {
	t.Helper()
	tr := &mcp.StreamableClientTransport{
		Endpoint:             url,
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		MaxRetries:           -1,
		DisableStandaloneSSE: true,
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0"}, nil).Connect(ctx, tr, nil)
	if err != nil {
		t.Fatalf("connect as %q: %v", token, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// TestGatewayCallsConnectorAsSessionUser: each user's tool calls reach the
// connector with a token signed for that user, whatever the process options
// say, and no password ever leaves the gateway.
func TestGatewayCallsConnectorAsSessionUser(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pub, url := gatewayFixture(t, hostileOptions(),
		map[string]string{"t-ivanova": "Иванова Мария", "t-petrov": "Петров Олег", "t-spaced": "  Сидоров Иван "})

	cases := []struct {
		token, user string
	}{
		{token: "t-ivanova", user: "Иванова Мария"},
		{token: "t-petrov", user: "Петров Олег"},
		{token: "t-ivanova", user: "Иванова Мария"}, // a second session of the same user
		{token: "t-spaced", user: "Сидоров Иван"},   // the name goes to 1C trimmed
	}
	for i, c := range cases {
		cs := connectGateway(t, ctx, url, c.token)
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_metadata_tree", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("case %d: call: %v", i, err)
		}
		if res.IsError || !strings.Contains(contentText(res), "Склады для "+c.user) {
			t.Fatalf("case %d: answer %s", i, contentText(res))
		}
		subs, denied, basic := pub.seen()
		if denied != 0 || basic != 0 || len(subs) == 0 || subs[len(subs)-1] != c.user {
			t.Fatalf("case %d: publication saw subs %q, denied %d, basic %d; want last %q", i, subs, denied, basic, c.user)
		}
	}
}

// TestGatewayToolsAreThoseOf1cLive: the gateway offers the core read tools of
// 1c-live, whatever profile the process was given.
func TestGatewayToolsAreThoseOf1cLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, url := gatewayFixture(t, hostileOptions(), map[string]string{"t-ivanova": "Иванова Мария"})
	cs := connectGateway(t, ctx, url, "t-ivanova")
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	got := map[string]bool{}
	for _, tool := range list.Tools {
		got[tool.Name] = true
	}
	want := listToolNames(t, ctx, newServer(options{baseURL: "http://localhost/base/hs/mcp-1c", toolsProfile: profileCore}))
	if len(got) != len(want) {
		t.Errorf("gateway has %d tools, 1c-live core has %d", len(got), len(want))
	}
	for _, name := range want {
		if !got[name] {
			t.Errorf("gateway lacks %s of 1c-live", name)
		}
	}
	for _, name := range append(append([]string(nil), writeToolNames...), "get_configuration_info") {
		if got[name] {
			t.Errorf("gateway offers %s, which 1c-live core does not", name)
		}
	}
}

// TestGatewayRefusesWithoutAcceptedToken: no token or an unknown one stops at
// the gateway; nothing reaches the publication.
func TestGatewayRefusesWithoutAcceptedToken(t *testing.T) {
	pub, url := gatewayFixture(t, options{}, map[string]string{"t-ivanova": "Иванова Мария"})
	for _, token := range []string{"", "t-unknown"} {
		status, _ := postInitialize(t, url, token, "")
		if status != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", token, status)
		}
	}
	if subs, denied, _ := pub.seen(); len(subs) != 0 || denied != 0 {
		t.Errorf("publication was called: subs %v, denied %d", subs, denied)
	}
}

// TestGatewaySessionBelongsToItsUser: a session opened by one user cannot be
// used with another user's token. The transport checks it by TokenInfo.UserID,
// which the gateway's verifier must fill.
func TestGatewaySessionBelongsToItsUser(t *testing.T) {
	_, url := gatewayFixture(t, options{}, map[string]string{"t-ivanova": "Иванова Мария", "t-petrov": "Петров Олег"})
	status, session := postInitialize(t, url, "t-ivanova", "")
	if status != http.StatusOK || session == "" {
		t.Fatalf("initialize: status %d, session %q", status, session)
	}
	if status, _ := postInitialize(t, url, "t-petrov", session); status != http.StatusForbidden {
		t.Errorf("another user on the session: status %d, want 403", status)
	}
}

// postInitialize sends a bare initialize request and returns the status and the
// session id the gateway assigned.
func postInitialize(t *testing.T, url, token, session string) (int, string) {
	t.Helper()
	body := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"0"}}}`
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if session != "" {
		req.Header.Set("Mcp-Session-Id", session)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post initialize: %v", err)
	}
	defer resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Mcp-Session-Id")
}
