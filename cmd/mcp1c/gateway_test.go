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
// accessTokenAuthentication: a request without a valid token of the gateway is
// refused, an accepted one is answered as the user named in sub.
type fakeJWTPublication struct {
	server *httptest.Server
	mu     sync.Mutex
	subs   []string // sub of every accepted request, in order
	denied int
}

func newFakeJWTPublication(t *testing.T) *fakeJWTPublication {
	t.Helper()
	p := &fakeJWTPublication{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		p.subs = append(p.subs, sub)
		p.mu.Unlock()
		if r.URL.Path != "/hs/mcp-1c/configuration" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "Бухгалтерия", "synonym": "Бухгалтерия для " + sub})
	}))
	t.Cleanup(p.server.Close)
	return p
}

func (p *fakeJWTPublication) seen() ([]string, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.subs...), p.denied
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

// startGateway serves the gateway over base with the users of verify.
func startGateway(t *testing.T, baseURL string, signer *gateway.Signer, verify auth.TokenVerifier) string {
	t.Helper()
	g := newGatewayServers(options{}, baseConfig{Name: "Тестовая база", URL: baseURL, User: "чужой", Password: "не должен уйти"}, signer)
	t.Cleanup(func() { _ = g.Close() })
	srv := httptest.NewServer(gatewayMCPHandler(g, verify, nil))
	t.Cleanup(srv.Close)
	return srv.URL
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
// connector with a token signed for that user, and no password of the base
// entry ever leaves the gateway.
func TestGatewayCallsConnectorAsSessionUser(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pub := newFakeJWTPublication(t)
	signer, err := gateway.NewSigner(gatewayTestKey, gateway.DefaultIssuer, gateway.DefaultAudience, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	url := startGateway(t, pub.server.URL+"/hs/mcp-1c", signer,
		staticVerifier(map[string]string{"t-ivanova": "Иванова Мария", "t-petrov": "Петров Олег"}))

	cases := []struct {
		token, user string
	}{
		{token: "t-ivanova", user: "Иванова Мария"},
		{token: "t-petrov", user: "Петров Олег"},
		{token: "t-ivanova", user: "Иванова Мария"}, // a second session of the same user
	}
	for i, c := range cases {
		cs := connectGateway(t, ctx, url, c.token)
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_configuration_info", Arguments: map[string]any{}})
		if err != nil {
			t.Fatalf("case %d: call: %v", i, err)
		}
		if res.IsError || !strings.Contains(contentText(res), "Бухгалтерия для "+c.user) {
			t.Fatalf("case %d: answer %s", i, contentText(res))
		}
		subs, denied := pub.seen()
		if denied != 0 || len(subs) == 0 || subs[len(subs)-1] != c.user {
			t.Fatalf("case %d: publication saw subs %v, denied %d; want last %q", i, subs, denied, c.user)
		}
	}
}

// TestGatewayRefusesWithoutAcceptedToken: no token or an unknown one stops at
// the gateway; nothing reaches the publication.
func TestGatewayRefusesWithoutAcceptedToken(t *testing.T) {
	pub := newFakeJWTPublication(t)
	signer, err := gateway.NewSigner(gatewayTestKey, gateway.DefaultIssuer, gateway.DefaultAudience, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	url := startGateway(t, pub.server.URL+"/hs/mcp-1c", signer, staticVerifier(map[string]string{"t-ivanova": "Иванова Мария"}))

	for _, token := range []string{"", "t-unknown"} {
		status, _ := postInitialize(t, url, token, "")
		if status != http.StatusUnauthorized {
			t.Errorf("token %q: status %d, want 401", token, status)
		}
	}
	if subs, denied := pub.seen(); len(subs) != 0 || denied != 0 {
		t.Errorf("publication was called: subs %v, denied %d", subs, denied)
	}
}

// TestGatewaySessionBelongsToItsUser: a session opened by one user cannot be
// used with another user's token. The transport checks it by TokenInfo.UserID,
// which the gateway's verifier must fill.
func TestGatewaySessionBelongsToItsUser(t *testing.T) {
	pub := newFakeJWTPublication(t)
	signer, err := gateway.NewSigner(gatewayTestKey, gateway.DefaultIssuer, gateway.DefaultAudience, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	url := startGateway(t, pub.server.URL+"/hs/mcp-1c", signer,
		staticVerifier(map[string]string{"t-ivanova": "Иванова Мария", "t-petrov": "Петров Олег"}))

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
