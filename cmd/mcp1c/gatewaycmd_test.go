package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway"
	"github.com/blessed2k/1C-WORKFLOW/internal/gateway/gatewaytest"
)

// fakeBasicPublication plays the publication where the gateway checks the
// password: Basic auth against passwords (1C user name -> password). «Без Роли»
// gets 403 as a user without the connector role, «Сбой» an error of 1C.
func fakeBasicPublication(t *testing.T, passwords map[string]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		switch {
		case !ok || passwords[user] == "" || passwords[user] != pass:
			w.Header().Set("WWW-Authenticate", `Basic realm="1C:Enterprise 8.3"`)
			w.WriteHeader(http.StatusUnauthorized)
		case user == "Без Роли":
			w.WriteHeader(http.StatusForbidden)
		case user == "Сбой":
			http.Error(w, "внутренняя ошибка сервера 1С", http.StatusInternalServerError)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "Бухгалтерия"})
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/hs/mcp-1c"
}

// startGatewayCommand runs what mcp1c gateway runs over fake publications and
// returns its public URL and the path of its journal.
func startGatewayCommand(t *testing.T, pub *fakeJWTPublication, loginBase string, allowed ...string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	srv := httptest.NewUnstartedServer(nil)
	c := gatewayConfig{
		listen: srv.Listener.Addr().String(), publicURL: "http://" + srv.Listener.Addr().String(),
		base: pub.server.URL + "/hs/mcp-1c", baseName: "Тестовая база", loginBase: loginBase,
		keyFile: write("jwt.key", string(gatewayTestKey)), issuer: gateway.DefaultIssuer, audience: gateway.DefaultAudience,
		lifetime: time.Minute, allowFile: write("allow.txt", strings.Join(allowed, "\n")),
		journal: filepath.Join(dir, "journal.jsonl"),
	}
	handler, closer, err := buildGateway(c)
	if err != nil {
		t.Fatalf("buildGateway: %v", err)
	}
	srv.Config.Handler = handler
	srv.Start()
	t.Cleanup(func() { srv.Close(); _ = closer.Close() })
	return c.publicURL, c.journal
}

// TestGatewayCommandSignInAndCall goes the way of Claude Code: sign-in through
// the authorization server, then tool calls with the work token, which reach
// 1C as the signed-in user and land in the journal.
func TestGatewayCommandSignInAndCall(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pub := newFakeJWTPublication(t)
	pub.mu.Lock()
	pub.noToken = map[string]bool{"Без Токена": true}
	pub.mu.Unlock()
	loginBase := fakeBasicPublication(t, map[string]string{"Смирнова Анна": "верный", "Без Токена": "верный", "Без Роли": "верный", "Сбой": "верный"})
	public, journalPath := startGatewayCommand(t, pub, loginBase, "Смирнова Анна", "Без Токена", "Без Роли", "Сбой")

	tok, err := gatewaytest.Login(ctx, public, "смирнова анна", "верный")
	if err != nil {
		t.Fatalf("sign-in: %v", err)
	}
	cs := connectGateway(t, ctx, public+gatewayMCPPath, tok.Access)
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "get_metadata_tree", Arguments: map[string]any{}})
	if err != nil || res.IsError || !strings.Contains(contentText(res), "Склады для Смирнова Анна") {
		t.Fatalf("call: %v %s", err, contentText(res))
	}

	journal, err := os.ReadFile(journalPath)
	if err != nil {
		t.Fatal(err)
	}
	var sawLogin, sawCall bool
	for _, line := range strings.Split(strings.TrimSpace(string(journal)), "\n") {
		var e gateway.Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("journal line %q: %v", line, err)
		}
		sawLogin = sawLogin || (e.Event == gateway.EventLogin && e.User == "Смирнова Анна")
		sawCall = sawCall || (e.Event == gateway.EventToolCall && e.User == "Смирнова Анна" && e.Tool == "get_metadata_tree" && e.Detail == "ok")
	}
	if !sawLogin || !sawCall {
		t.Errorf("journal lacks the sign-in or the call:\n%s", journal)
	}
	if strings.Contains(string(journal), "верный") || strings.Contains(string(journal), tok.Access) {
		t.Errorf("journal holds a password or a token:\n%s", journal)
	}

	cases := []struct {
		user, password string
		status         int
		text           string
	}{
		{user: "Смирнова Анна", password: "неверный", status: http.StatusUnauthorized, text: "Неверное имя пользователя или пароль"},
		{user: "Без Токена", password: "верный", status: http.StatusForbidden, text: "не включена аутентификация токеном доступа"},
		{user: "Без Роли", password: "верный", status: http.StatusForbidden, text: "нет роли MCP_ИспользованиеКоннектора"},
		{user: "Сбой", password: "верный", status: http.StatusBadGateway, text: "1С сейчас не отвечает"},
		{user: "Петров Олег", password: "верный", status: http.StatusForbidden, text: "не разрешено"},
	}
	for _, c := range cases {
		_, err := gatewaytest.Login(ctx, public, c.user, c.password)
		var he *gatewaytest.HTTPError
		if !errors.As(err, &he) || he.Status != c.status || !strings.Contains(he.Body, c.text) {
			t.Errorf("sign-in of %s: %v; want %d with %q", c.user, err, c.status, c.text)
		}
	}
}

// TestGatewayCommandPointsClientsToSignIn: a request without a token gets 401
// with the address of the protected resource metadata, which names the gateway
// as the authorization server.
func TestGatewayCommandPointsClientsToSignIn(t *testing.T) {
	pub := newFakeJWTPublication(t)
	public, _ := startGatewayCommand(t, pub, fakeBasicPublication(t, nil), "Смирнова Анна")
	resp, err := http.Post(public+gatewayMCPPath, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	challenge := resp.Header.Get("WWW-Authenticate")
	want := public + gateway.PathProtectedResource + gatewayMCPPath
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(challenge, want) {
		t.Fatalf("status %d, WWW-Authenticate %q; want 401 pointing to %s", resp.StatusCode, challenge, want)
	}
	resp, err = http.Get(want)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), `"authorization_servers":["`+public+`"]`) {
		t.Errorf("metadata: %s", body)
	}
}

func TestParseGatewayFlags(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
		check   func(t *testing.T, c gatewayConfig)
	}{
		{name: "defaults", args: []string{"-base", "http://1c/cmtest-jwt/hs/mcp-1c"}, check: func(t *testing.T, c gatewayConfig) {
			if c.listen != gatewayDefaultListen || c.publicURL != "http://"+gatewayDefaultListen || c.loginBase != c.base {
				t.Errorf("config %+v", c)
			}
			if c.lifetime != gateway.DefaultJWTLifetime || c.issuer != gateway.DefaultIssuer || c.audience != gateway.DefaultAudience {
				t.Errorf("JWT settings %+v", c)
			}
		}},
		{name: "no base", args: nil, wantErr: "-base"},
		{name: "JWT minutes", args: []string{"-base", "http://1c/x", "-jwt-minutes", "7"}, check: func(t *testing.T, c gatewayConfig) {
			if c.lifetime != 7*time.Minute {
				t.Errorf("lifetime %v, want 7m", c.lifetime)
			}
		}},
		{name: "JWT minutes zero", args: []string{"-base", "http://1c/x", "-jwt-minutes", "0"}, wantErr: "-jwt-minutes"},
		{name: "http beyond loopback", args: []string{"-base", "http://1c/x", "-listen", "0.0.0.0:8787"}, wantErr: "localhost"},
		{name: "https public, listening beyond loopback", args: []string{"-base", "http://1c/x", "-listen", "0.0.0.0:8787", "-public-url", "https://gw.example"}, wantErr: "localhost"},
		{name: "http public name", args: []string{"-base", "http://1c/x", "-public-url", "http://gw.example"}, wantErr: "localhost"},
		{name: "public URL not http", args: []string{"-base", "http://1c/x", "-public-url", "ftp://127.0.0.1"}, wantErr: "-public-url"},
		{name: "https front on this machine", args: []string{"-base", "http://1c/x", "-public-url", "https://gw.example"}, check: func(t *testing.T, c gatewayConfig) {
			if c.listen != gatewayDefaultListen || c.publicURL != "https://gw.example" {
				t.Errorf("config %+v", c)
			}
		}},
		{name: "localhost name", args: []string{"-base", "http://1c/x", "-public-url", "http://localhost:8787/"}, check: func(t *testing.T, c gatewayConfig) {
			if c.publicURL != "http://localhost:8787" {
				t.Errorf("publicURL %q", c.publicURL)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("MCP_1C_GATEWAY_BASE", "")
			cfg, err := parseGatewayFlags(c.args, io.Discard)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err %v, want one about %s", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, cfg)
		})
	}
}
