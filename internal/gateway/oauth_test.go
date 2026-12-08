package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway/gatewaytest"
)

// authFixture is an authorization server over a fake 1C (passwords below)
// with a protected endpoint /mcp that answers with the user of the token.
type authFixture struct {
	t        *testing.T
	as       *AuthServer
	url      string
	allow    string // path of the allowlist file
	journal  *bytes.Buffer
	mu       sync.Mutex
	clock    time.Time
	checked  []string // users whose password went to 1C
	password map[string]string
}

func newAuthFixture(t *testing.T, allowed ...string) *authFixture {
	t.Helper()
	f := &authFixture{
		// The clock starts now: the bearer middleware of go-sdk checks the expiry
		// against the wall clock as well.
		t: t, clock: time.Now(), journal: &bytes.Buffer{},
		allow:    filepath.Join(t.TempDir(), "allow.txt"),
		password: map[string]string{"Иванова Мария": "верный", "Петров Олег": "верный", "Без Токена": "верный"},
	}
	f.writeAllow(allowed...)
	allow, err := NewAllowlist(f.allow)
	if err != nil {
		t.Fatal(err)
	}
	check := func(_ context.Context, user, password string) error {
		f.mu.Lock()
		f.checked = append(f.checked, user)
		f.mu.Unlock()
		if f.password[user] != password {
			return ErrBadCredentials
		}
		if user == "Без Токена" {
			return errors.New("в 1С у пользователя не включена аутентификация токеном доступа")
		}
		return nil
	}
	journal := NewJournal(f.journal)
	journal.now = f.now
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.as = NewAuthServer(srv.URL, srv.URL+"/mcp", allow, check, journal)
	f.as.now = f.now
	f.as.Register(mux)
	mux.Handle("/mcp", auth.RequireBearerToken(f.as.Verify, &auth.RequireBearerTokenOptions{ResourceMetadataURL: f.as.ResourceMetadataURL()})(
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, auth.TokenInfoFromContext(r.Context()).UserID)
		})))
	return f
}

func (f *authFixture) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *authFixture) advance(d time.Duration) {
	f.mu.Lock()
	f.clock = f.clock.Add(d)
	f.mu.Unlock()
}

// writeAllow rewrites the allowlist; the time stamp is moved so that the change
// is seen even within one tick of the file system clock.
func (f *authFixture) writeAllow(names ...string) {
	f.t.Helper()
	body := "# допуск шлюза\n" + strings.Join(names, "\r\n") + "\n"
	if err := os.WriteFile(f.allow, []byte(body), 0o600); err != nil {
		f.t.Fatal(err)
	}
	stamp := time.Now().Add(time.Duration(len(names)+1) * time.Second)
	if err := os.Chtimes(f.allow, stamp, stamp); err != nil {
		f.t.Fatal(err)
	}
}

func (f *authFixture) login(user, password string) (gatewaytest.Tokens, error) {
	return gatewaytest.Login(context.Background(), f.url, user, password)
}

// mcpAs calls /mcp with token and returns the status and the user it answered.
func (f *authFixture) mcpAs(token string) (int, string) {
	f.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.url+"/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		f.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func (f *authFixture) refresh(t gatewaytest.Tokens) (gatewaytest.Tokens, error) {
	return gatewaytest.Token(context.Background(), f.url+pathToken, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}, "client_id": {t.ClientID},
	})
}

func (f *authFixture) checkedUsers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.checked...)
}

func (f *authFixture) journalText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.journal.String()
}

func mustLogin(t *testing.T, f *authFixture, user, password string) gatewaytest.Tokens {
	t.Helper()
	tok, err := f.login(user, password)
	if err != nil {
		t.Fatalf("login %s: %v", user, err)
	}
	return tok
}

func TestAuthServerSignInGivesTokenOfTheListedUser(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	tok := mustLogin(t, f, "  иванова мария ", "верный")
	if tok.ExpiresIn != int(AccessTokenTTL.Seconds()) {
		t.Errorf("expires_in = %d, want %d", tok.ExpiresIn, int(AccessTokenTTL.Seconds()))
	}
	if status, user := f.mcpAs(tok.Access); status != http.StatusOK || user != "Иванова Мария" {
		t.Fatalf("/mcp: %d %q, want 200 and the spelling of the list", status, user)
	}
	j := f.journalText()
	if !strings.Contains(j, `"event":"login"`) || !strings.Contains(j, "Иванова Мария") {
		t.Errorf("journal has no sign-in: %s", j)
	}
	if strings.Contains(j, "верный") || strings.Contains(j, tok.Access) || strings.Contains(j, tok.Refresh) {
		t.Errorf("journal holds a password or a token: %s", j)
	}
}

func TestAuthServerLifetimes(t *testing.T) {
	cases := []struct {
		name        string
		after       time.Duration // since sign-in, before the action
		refreshAt   time.Duration // refresh first at this point (0: no refresh)
		wantAccess  bool          // the work token of the last issue still works
		wantRefresh bool          // a refresh at the end works
	}{
		{name: "fresh", after: 59 * time.Minute, wantAccess: true, wantRefresh: true},
		{name: "work token past an hour", after: 61 * time.Minute, wantAccess: false, wantRefresh: true},
		{name: "renewed at 23h, still within the day", refreshAt: 23 * time.Hour, after: 30 * time.Minute, wantAccess: true, wantRefresh: true},
		{name: "renewed at 23h30, cut at the day", refreshAt: 23*time.Hour + 30*time.Minute, after: 31 * time.Minute, wantAccess: false, wantRefresh: false},
		{name: "past the day", after: 24*time.Hour + time.Minute, wantAccess: false, wantRefresh: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария")
			tok := mustLogin(t, f, "Иванова Мария", "верный")
			if c.refreshAt > 0 {
				f.advance(c.refreshAt)
				next, err := f.refresh(tok)
				if err != nil {
					t.Fatalf("refresh at %v: %v", c.refreshAt, err)
				}
				if left := GrantTTL - c.refreshAt; time.Duration(next.ExpiresIn)*time.Second > left {
					t.Errorf("work token lives %ds past the end of the sign-in (%v left)", next.ExpiresIn, left)
				}
				tok = next
			}
			f.advance(c.after)
			if status, _ := f.mcpAs(tok.Access); (status == http.StatusOK) != c.wantAccess {
				t.Errorf("work token: status %d, want works=%v", status, c.wantAccess)
			}
			if _, err := f.refresh(tok); (err == nil) != c.wantRefresh {
				t.Errorf("refresh: err %v, want works=%v", err, c.wantRefresh)
			}
		})
	}
}

func TestAuthServerRefreshRotates(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	tok := mustLogin(t, f, "Иванова Мария", "верный")
	other := tok
	other.ClientID = "чужой клиент"
	if _, err := f.refresh(other); err == nil {
		t.Fatal("refresh token of one client renewed for another")
	}
	// The refresh token died on the failed try as well: a stolen one is spent.
	if _, err := f.refresh(tok); err == nil {
		t.Fatal("refresh token works after a try by another client")
	}

	tok = mustLogin(t, f, "Иванова Мария", "верный")
	next, err := f.refresh(tok)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if next.Access == tok.Access || next.Refresh == tok.Refresh {
		t.Error("refresh handed out the same tokens")
	}
	if _, err := f.refresh(tok); err == nil {
		t.Error("used refresh token renewed again")
	}
	if status, user := f.mcpAs(next.Access); status != http.StatusOK || user != "Иванова Мария" {
		t.Errorf("renewed work token: %d %q", status, user)
	}
}

func TestAuthServerRevokeEndsTheSignIn(t *testing.T) {
	for _, which := range []string{"access", "refresh"} {
		t.Run(which, func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария")
			tok := mustLogin(t, f, "Иванова Мария", "верный")
			kept := mustLogin(t, f, "Иванова Мария", "верный") // another sign-in of the same user
			token := tok.Access
			if which == "refresh" {
				token = tok.Refresh
			}
			resp, err := http.PostForm(f.url+pathRevoke, url.Values{"token": {token}})
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("revoke: status %d", resp.StatusCode)
			}
			if status, _ := f.mcpAs(tok.Access); status != http.StatusUnauthorized {
				t.Errorf("revoked work token: status %d", status)
			}
			if _, err := f.refresh(tok); err == nil {
				t.Error("revoked refresh token renewed")
			}
			if status, _ := f.mcpAs(kept.Access); status != http.StatusOK {
				t.Errorf("another sign-in was revoked too: status %d", status)
			}
		})
	}
}

func TestAuthServerAllowlist(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария", "Петров Олег")
	if _, err := f.login("Сидоров Иван", "любой"); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("login outside the list: %v, want 403", err)
	}
	if contains(f.checkedUsers(), "Сидоров Иван") {
		t.Error("the password of a user outside the list went to 1C")
	}
	if !strings.Contains(f.journalText(), `"event":"login_denied"`) {
		t.Error("refusal is not in the journal")
	}

	ivanova := mustLogin(t, f, "Иванова Мария", "верный")
	petrov := mustLogin(t, f, "Петров Олег", "верный")
	f.writeAllow("Петров Олег")
	if status, _ := f.mcpAs(ivanova.Access); status != http.StatusUnauthorized {
		t.Errorf("removed user: status %d, want 401", status)
	}
	if _, err := f.refresh(ivanova); err == nil {
		t.Error("removed user renewed the token")
	}
	if _, err := f.login("Иванова Мария", "верный"); !isStatus(err, http.StatusForbidden) {
		t.Errorf("removed user signed in again: %v", err)
	}
	if status, user := f.mcpAs(petrov.Access); status != http.StatusOK || user != "Петров Олег" {
		t.Errorf("user still on the list: %d %q", status, user)
	}

	if err := os.Remove(f.allow); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.mcpAs(petrov.Access); status != http.StatusUnauthorized {
		t.Errorf("list gone, the gateway still lets in: status %d", status)
	}
}

func TestAuthServerSignInRefusals(t *testing.T) {
	cases := []struct {
		name, user, password string
		status               int
		text                 string
	}{
		{name: "wrong password", user: "Иванова Мария", password: "неверный", status: http.StatusUnauthorized, text: "Неверное имя пользователя или пароль 1С."},
		{name: "no token authentication in 1C", user: "Без Токена", password: "верный", status: http.StatusForbidden, text: "аутентификация токеном доступа"},
		{name: "empty name", user: " ", password: "верный", status: http.StatusForbidden, text: "не разрешено"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария", "Без Токена")
			_, err := f.login(c.user, c.password)
			var he *gatewaytest.HTTPError
			if !errors.As(err, &he) || he.Status != c.status || !strings.Contains(he.Body, c.text) {
				t.Fatalf("login: %v; want %d with %q", err, c.status, c.text)
			}
			if !strings.Contains(he.Body, `name="request"`) {
				t.Error("the form is not offered again")
			}
		})
	}
}

func TestAuthServerAuthorizeRefusals(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	clientID := registerClient(t, f, gatewaytest.RedirectURI)
	sum := sha256.Sum256([]byte(strings.Repeat("v", 50)))
	good := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {gatewaytest.RedirectURI},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"state": {"s"}, "resource": {f.url + "/mcp/"},
	}
	cases := []struct {
		name     string
		change   map[string]string
		status   int    // page status, or 302
		errParam string // error of the redirect
	}{
		{name: "valid", status: http.StatusOK},
		{name: "unknown client", change: map[string]string{"client_id": "нет"}, status: http.StatusBadRequest},
		{name: "foreign return address", change: map[string]string{"redirect_uri": "https://evil.example/cb"}, status: http.StatusBadRequest},
		{name: "no PKCE", change: map[string]string{"code_challenge": ""}, status: http.StatusFound, errParam: "invalid_request"},
		{name: "plain PKCE", change: map[string]string{"code_challenge_method": "plain"}, status: http.StatusFound, errParam: "invalid_request"},
		{name: "token response", change: map[string]string{"response_type": "token"}, status: http.StatusFound, errParam: "unsupported_response_type"},
		{name: "another resource", change: map[string]string{"resource": "https://other.example/mcp"}, status: http.StatusFound, errParam: "invalid_target"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q := url.Values{}
			for k, v := range good {
				q[k] = v
			}
			for k, v := range c.change {
				q.Set(k, v)
			}
			resp, err := noFollow.Get(f.url + pathAuthorize + "?" + q.Encode())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != c.status {
				t.Fatalf("status %d, want %d", resp.StatusCode, c.status)
			}
			if c.errParam != "" {
				loc, _ := url.Parse(resp.Header.Get("Location"))
				if !strings.HasPrefix(loc.String(), gatewaytest.RedirectURI) || loc.Query().Get("error") != c.errParam || loc.Query().Get("state") != "s" {
					t.Errorf("redirect %s, want error %s to the client with the state", loc, c.errParam)
				}
			}
		})
	}
}

func TestAuthServerCodeExchangeRefusals(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	clientID := registerClient(t, f, gatewaytest.RedirectURI)
	verifier := strings.Repeat("v", 50)
	code := authorizeAndSignIn(t, f, clientID, verifier)
	exchange := func(code, redirect, verifier string) error {
		_, err := gatewaytest.Token(context.Background(), f.url+pathToken, url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
			"client_id": {clientID}, "code_verifier": {verifier},
		})
		return err
	}
	if err := exchange(code, gatewaytest.RedirectURI, strings.Repeat("w", 50)); !isStatus(err, http.StatusBadRequest) {
		t.Fatalf("wrong verifier: %v", err)
	}
	if err := exchange(code, gatewaytest.RedirectURI, verifier); err == nil {
		t.Fatal("a code was exchanged after a failed try")
	}

	code = authorizeAndSignIn(t, f, clientID, verifier)
	if err := exchange(code, "http://127.0.0.1:9/other", verifier); err == nil {
		t.Fatal("code exchanged for another return address")
	}
	code = authorizeAndSignIn(t, f, clientID, verifier)
	f.advance(codeTTL + time.Second)
	if err := exchange(code, gatewaytest.RedirectURI, verifier); err == nil {
		t.Fatal("stale code exchanged")
	}
	code = authorizeAndSignIn(t, f, clientID, verifier)
	if err := exchange(code, gatewaytest.RedirectURI, verifier); err != nil {
		t.Fatalf("valid exchange: %v", err)
	}
	if err := exchange(code, gatewaytest.RedirectURI, verifier); err == nil {
		t.Fatal("code exchanged twice")
	}
}

func TestAuthServerRegisterChecksReturnAddresses(t *testing.T) {
	f := newAuthFixture(t)
	cases := []struct {
		uris   []string
		status int
	}{
		{uris: []string{"http://localhost:33418/callback"}, status: http.StatusCreated},
		{uris: []string{"https://claude.ai/api/mcp/auth_callback"}, status: http.StatusCreated},
		{uris: []string{"http://evil.example/cb"}, status: http.StatusBadRequest},
		{uris: []string{"https://claude.ai/cb#frag"}, status: http.StatusBadRequest},
		{uris: nil, status: http.StatusBadRequest},
	}
	for _, c := range cases {
		body, _ := json.Marshal(map[string]any{"redirect_uris": c.uris})
		resp, err := http.Post(f.url+pathRegister, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.status {
			t.Errorf("register %v: status %d, want %d", c.uris, resp.StatusCode, c.status)
		}
	}
}

func TestAuthServerDiscovery(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	req, _ := http.NewRequest(http.MethodPost, f.url+"/mcp", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	challenge := resp.Header.Get("WWW-Authenticate")
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(challenge, f.as.ResourceMetadataURL()) {
		t.Fatalf("no token: %d, WWW-Authenticate %q", resp.StatusCode, challenge)
	}
	for _, path := range []string{PathProtectedResource, PathProtectedResource + "/mcp"} {
		resp, err := http.Get(f.url + path)
		if err != nil {
			t.Fatal(err)
		}
		var prm struct {
			Resource string   `json:"resource"`
			Servers  []string `json:"authorization_servers"`
		}
		err = json.NewDecoder(resp.Body).Decode(&prm)
		resp.Body.Close()
		if err != nil || prm.Resource != f.url+"/mcp" || len(prm.Servers) != 1 || prm.Servers[0] != f.url {
			t.Errorf("%s: %+v, %v", path, prm, err)
		}
	}
}

var requestIDField = regexp.MustCompile(`name="request" value="([^"]+)"`)

var noFollow = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func registerClient(t *testing.T, f *authFixture, redirect string) string {
	t.Helper()
	resp, err := http.Post(f.url+pathRegister, "application/json", strings.NewReader(`{"redirect_uris":["`+redirect+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		ClientID string `json:"client_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ClientID == "" {
		t.Fatalf("register: %v", err)
	}
	return out.ClientID
}

// authorizeAndSignIn runs the browser part for Иванова and returns the code.
func authorizeAndSignIn(t *testing.T, f *authFixture, clientID, verifier string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {gatewaytest.RedirectURI},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	resp, err := http.Get(f.url + pathAuthorize + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	m := requestIDField.FindSubmatch(page)
	if m == nil {
		t.Fatalf("no form: %s", page)
	}
	resp, err = noFollow.PostForm(f.url+pathLogin, url.Values{"request": {string(m[1])}, "username": {"Иванова Мария"}, "password": {"верный"}})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	loc, _ := url.Parse(resp.Header.Get("Location"))
	if resp.StatusCode != http.StatusFound || loc.Query().Get("code") == "" {
		t.Fatalf("sign-in: %d %s", resp.StatusCode, loc)
	}
	return loc.Query().Get("code")
}

func isStatus(err error, status int) bool {
	var he *gatewaytest.HTTPError
	return errors.As(err, &he) && he.Status == status
}
