package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway/gatewaytest"
)

// testSecret signs client ids in the tests.
var testSecret = []byte(strings.Repeat("k", MinKeyBytes))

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
	checked  []string        // users whose password went to 1C
	slept    []time.Duration // how long refused sign-ins were held back
	password map[string]string
	inCheck  func() // runs inside the password check, if set
}

func newAuthFixture(t *testing.T, allowed ...string) *authFixture {
	t.Helper()
	f := &authFixture{
		// The clock starts now: the bearer middleware of go-sdk checks the expiry
		// against the wall clock as well.
		t: t, clock: time.Now(), journal: &bytes.Buffer{},
		allow: filepath.Join(t.TempDir(), "allow.txt"),
		password: map[string]string{
			"Иванова Мария": "верный", "Петров Олег": "верный", "Без Токена": "верный", "Недоступна": "верный",
		},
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
		if f.inCheck != nil {
			f.inCheck()
		}
		switch {
		case f.password[user] != password:
			return ErrBadCredentials
		case user == "Без Токена":
			return fmt.Errorf("%w: в 1С у пользователя не включена аутентификация токеном доступа", ErrNoAccess)
		case user == "Недоступна":
			return errors.New("1С не ответила на проверку пароля: dial tcp 10.0.0.5:80: connection refused")
		}
		return nil
	}
	journal := NewJournal(f.journal)
	journal.now = f.now
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.url = srv.URL
	f.as = NewAuthServer(srv.URL, srv.URL+"/mcp", testSecret, allow, check, journal)
	f.as.now = f.now
	f.as.pause = func(_ context.Context, d time.Duration) {
		f.mu.Lock()
		f.slept = append(f.slept, d)
		f.mu.Unlock()
	}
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
	next, err := f.refresh(tok)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if next.Access == tok.Access || next.Refresh == tok.Refresh {
		t.Error("refresh handed out the same tokens")
	}
	// One live work token per sign-in: renewals do not pile tokens up.
	if status, _ := f.mcpAs(tok.Access); status != http.StatusUnauthorized {
		t.Errorf("previous work token: status %d, want 401", status)
	}
	if status, user := f.mcpAs(next.Access); status != http.StatusOK || user != "Иванова Мария" {
		t.Errorf("renewed work token: %d %q", status, user)
	}
}

// TestAuthServerTokenReuseRevokesTheSignIn: a token that comes back after it
// was spent was copied; the sign-in it belongs to ends for both holders.
func TestAuthServerTokenReuseRevokesTheSignIn(t *testing.T) {
	cases := []struct {
		name string
		// misuse spends tok the wrong way and returns the tokens the client holds then
		misuse func(t *testing.T, f *authFixture, tok gatewaytest.Tokens) gatewaytest.Tokens
	}{
		{name: "old refresh token", misuse: func(t *testing.T, f *authFixture, tok gatewaytest.Tokens) gatewaytest.Tokens {
			next, err := f.refresh(tok)
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if _, err := f.refresh(tok); err == nil {
				t.Fatal("spent refresh token renewed again")
			}
			return next
		}},
		{name: "refresh by another client", misuse: func(t *testing.T, f *authFixture, tok gatewaytest.Tokens) gatewaytest.Tokens {
			other := tok
			other.ClientID = "чужой клиент"
			if _, err := f.refresh(other); err == nil {
				t.Fatal("refresh token of one client renewed for another")
			}
			return tok
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария")
			held := c.misuse(t, f, mustLogin(t, f, "Иванова Мария", "верный"))
			if status, _ := f.mcpAs(held.Access); status != http.StatusUnauthorized {
				t.Errorf("work token after the reuse: status %d, want 401", status)
			}
			if _, err := f.refresh(held); err == nil {
				t.Error("refresh token after the reuse renewed")
			}
			if !strings.Contains(f.journalText(), `"event":"access_denied"`) {
				t.Errorf("reuse is not in the journal: %s", f.journalText())
			}
		})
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
	if _, err := f.login("Сидоров Иван", "любой"); !isStatus(err, http.StatusUnauthorized) {
		t.Fatalf("login outside the list: %v, want 401", err)
	}
	if slices.Contains(f.checkedUsers(), "Сидоров Иван") {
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
	if !strings.Contains(f.journalText(), `"event":"access_denied","user":"Иванова Мария"`) {
		t.Errorf("refusal of the removed user is not in the journal: %s", f.journalText())
	}
	if _, err := f.refresh(ivanova); err == nil {
		t.Error("removed user renewed the token")
	}
	if _, err := f.login("Иванова Мария", "верный"); !isStatus(err, http.StatusUnauthorized) {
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
		{name: "no token authentication in 1C", user: "Без Токена", password: "верный", status: http.StatusForbidden, text: "Нет доступа к 1С через шлюз: в 1С у пользователя не включена аутентификация токеном доступа."},
		{name: "1C does not answer", user: "Недоступна", password: "верный", status: http.StatusBadGateway, text: "1С сейчас не отвечает"},
		{name: "empty name", user: " ", password: "верный", status: http.StatusBadRequest, text: "Введите имя пользователя 1С."},
		{name: "name not on the list", user: "Иванова Мари", password: "верный", status: http.StatusUnauthorized, text: "Неверное имя пользователя или пароль 1С."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария", "Без Токена", "Недоступна")
			_, err := f.login(c.user, c.password)
			var he *gatewaytest.HTTPError
			if !errors.As(err, &he) || he.Status != c.status || !strings.Contains(he.Body, c.text) {
				t.Fatalf("login: %v; want %d with %q", err, c.status, c.text)
			}
			if !strings.Contains(he.Body, `name="request"`) {
				t.Error("the form is not offered again")
			}
			if strings.Contains(he.Body, "10.0.0.5") {
				t.Error("the page shows the address of 1C")
			}
		})
	}
	// What the page hides, the journal keeps.
	f := newAuthFixture(t, "Недоступна")
	_, _ = f.login("Недоступна", "верный")
	if !strings.Contains(f.journalText(), "10.0.0.5") {
		t.Errorf("the journal lacks the cause: %s", f.journalText())
	}
}

var errorOnPage = regexp.MustCompile(`<p class="error">([^<]*)</p>`)

// TestAuthServerRefusalDoesNotTellListedNames: a name outside the allowlist
// and a wrong password of a listed name are refused alike (status, text, the
// time the answer is held back), so the page does not tell who is on the list.
// The journal keeps the cause.
func TestAuthServerRefusalDoesNotTellListedNames(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	refusal := func(user string) (int, string) {
		t.Helper()
		_, err := f.login(user, "неверный")
		var he *gatewaytest.HTTPError
		if !errors.As(err, &he) {
			t.Fatalf("login %s: %v, want a refusal", user, err)
		}
		m := errorOnPage.FindStringSubmatch(he.Body)
		if m == nil {
			t.Fatalf("login %s: no error on the page: %s", user, he.Body)
		}
		return he.Status, m[1]
	}
	listedStatus, listedText := refusal("Иванова Мария")
	otherStatus, otherText := refusal("Сидоров Иван")
	if listedStatus != otherStatus || listedText != otherText {
		t.Errorf("listed name: %d %q; name outside the list: %d %q", listedStatus, listedText, otherStatus, otherText)
	}
	if strings.Contains(otherText, "Сидоров") || strings.Contains(otherText, "списк") {
		t.Errorf("the page tells the name is not on the list: %q", otherText)
	}
	f.mu.Lock()
	slept := append([]time.Duration(nil), f.slept...)
	f.mu.Unlock()
	if len(slept) != 2 || slept[0] != loginFailFloor || slept[1] != loginFailFloor {
		t.Errorf("refusals held back for %v, want twice %v", slept, loginFailFloor)
	}
	for _, cause := range []string{"неверное имя пользователя или пароль", "нет в списке допуска"} {
		if !strings.Contains(f.journalText(), cause) {
			t.Errorf("the journal lacks %q: %s", cause, f.journalText())
		}
	}
}

// TestAuthServerPausesANameAfterFailedSignIns: five refused sign-ins under one
// name and the name is refused for 15 minutes without asking 1C, the right
// password included. A name outside the allowlist is paused the same way, or
// the pause would tell who is on the list.
func TestAuthServerPausesANameAfterFailedSignIns(t *testing.T) {
	cases := []struct {
		name, user string
		listed     bool
	}{
		{name: "listed name", user: "Иванова Мария", listed: true},
		{name: "listed name in another case", user: "иванова мария", listed: true},
		{name: "name outside the list", user: "Сидоров Иван"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария")
			for i := range 5 {
				// The spelling varies: one name however it is typed.
				user := c.user
				if i%2 == 1 {
					user = strings.ToUpper(c.user)
				}
				if _, err := f.login(user, "неверный"); !isStatus(err, http.StatusUnauthorized) {
					t.Fatalf("failed sign-in %d: %v, want 401", i+1, err)
				}
			}
			asked := len(f.checkedUsers())
			_, err := f.login(c.user, "верный")
			var he *gatewaytest.HTTPError
			if !errors.As(err, &he) || he.Status != http.StatusTooManyRequests || !strings.Contains(he.Body, "Слишком много неудачных попыток входа") {
				t.Fatalf("sign-in during the pause: %v, want 429 naming the pause", err)
			}
			if !strings.Contains(he.Body, "15 мин") {
				t.Errorf("the page does not say how long to wait: %s", errorOnPage.FindString(he.Body))
			}
			if got := len(f.checkedUsers()); got != asked {
				t.Errorf("1C was asked %d more times during the pause", got-asked)
			}
			if !strings.Contains(f.journalText(), "пауза после неудачных входов") {
				t.Errorf("the pause is not in the journal: %s", f.journalText())
			}

			f.advance(15*time.Minute + time.Second)
			_, err = f.login(c.user, "верный")
			if c.listed && err != nil {
				t.Errorf("after the pause the right password is refused: %v", err)
			}
			if !c.listed && !isStatus(err, http.StatusUnauthorized) {
				t.Errorf("after the pause a name outside the list: %v, want 401", err)
			}
		})
	}
}

// TestAuthServerSignInForgetsEarlierFailures: failures count in a row, a
// sign-in that passed starts the count anew, and so does a quiet 15 minutes.
func TestAuthServerSignInForgetsEarlierFailures(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	fail := func(n int) {
		t.Helper()
		for range n {
			if _, err := f.login("Иванова Мария", "неверный"); !isStatus(err, http.StatusUnauthorized) {
				t.Fatalf("failed sign-in: %v, want 401", err)
			}
		}
	}
	fail(4)
	mustLogin(t, f, "Иванова Мария", "верный")
	fail(4)
	mustLogin(t, f, "Иванова Мария", "верный")

	fail(4)
	f.advance(15*time.Minute + time.Second)
	fail(4)
	mustLogin(t, f, "Иванова Мария", "верный")
}

// TestAuthServerCountsSignInsSentAtOnce: guesses sent at once are counted
// before 1C answers the first of them, so a burst does not get more tries
// than five.
func TestAuthServerCountsSignInsSentAtOnce(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	const burst = 8
	var mu sync.Mutex
	inCheck, done := 0, 0
	release := make(chan struct{})
	f.inCheck = func() {
		mu.Lock()
		inCheck++
		mu.Unlock()
		<-release
	}
	statuses := make(chan int, burst)
	for range burst {
		go func() {
			_, err := f.login("Иванова Мария", "неверный")
			var he *gatewaytest.HTTPError
			status := 0
			if errors.As(err, &he) {
				status = he.Status
			}
			mu.Lock()
			done++
			mu.Unlock()
			statuses <- status
		}()
	}
	// Every sign-in of the burst is either held in the check or already refused.
	deadline := time.Now().Add(10 * time.Second)
	for {
		mu.Lock()
		settled := inCheck+done == burst
		mu.Unlock()
		if settled || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(release)
	paused := 0
	for range burst {
		if <-statuses == http.StatusTooManyRequests {
			paused++
		}
	}
	if got := len(f.checkedUsers()); got != 5 || paused != burst-5 {
		t.Errorf("of %d sign-ins at once %d went to 1C and %d were paused; want 5 and %d", burst, got, paused, burst-5)
	}
}

// TestAuthServerCountsOnlyWrongNamesAndPasswords: a sign-in refused for
// another cause (1C does not answer, the user lacks token authentication) is
// not a guess and never pauses the name.
func TestAuthServerCountsOnlyWrongNamesAndPasswords(t *testing.T) {
	cases := []struct {
		user   string
		status int
	}{
		{user: "Недоступна", status: http.StatusBadGateway},
		{user: "Без Токена", status: http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.user, func(t *testing.T) {
			f := newAuthFixture(t, c.user)
			for i := range 7 {
				if _, err := f.login(c.user, "верный"); !isStatus(err, c.status) {
					t.Fatalf("sign-in %d: %v, want %d", i+1, err, c.status)
				}
			}
		})
	}
}

// TestAuthServerCapsPasswordChecks: 1C is asked about at most 30 passwords a
// minute, all names together; the sign-in over the cap is refused without
// asking 1C and is not a failure of the name.
func TestAuthServerCapsPasswordChecks(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария", "Петров Олег")
	for i := range 30 {
		user := "Иванова Мария"
		if i%2 == 1 {
			user = "Петров Олег"
		}
		mustLogin(t, f, user, "верный")
	}
	_, err := f.login("Иванова Мария", "верный")
	var he *gatewaytest.HTTPError
	if !errors.As(err, &he) || he.Status != http.StatusTooManyRequests || !strings.Contains(he.Body, "Сейчас слишком много попыток входа") {
		t.Fatalf("sign-in over the cap: %v, want 429 naming the cap", err)
	}
	if got := len(f.checkedUsers()); got != 30 {
		t.Errorf("1C was asked %d times, want 30", got)
	}
	if !strings.Contains(f.journalText(), "общий потолок проверок пароля") {
		t.Errorf("the cap is not in the journal: %s", f.journalText())
	}
	f.advance(time.Minute + time.Second)
	mustLogin(t, f, "Иванова Мария", "верный")
}

// TestAuthServerFormSentTwice: the form of one page sent twice (a double
// click: the browser drops the first answer and shows the second) signs in
// with the second answer, and only one code of the page is ever valid.
func TestAuthServerFormSentTwice(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprint("concurrent=", concurrent), func(t *testing.T) {
			f := newAuthFixture(t, "Иванова Мария")
			clientID := registerClient(t, f, gatewaytest.RedirectURI)
			verifier := strings.Repeat("v", 50)
			request := openSignInPage(t, f, clientID, verifier)
			if concurrent {
				var both sync.WaitGroup
				both.Add(2)
				f.inCheck = func() { both.Done(); both.Wait() } // both forms are past the lookup of the page
			}
			submit := func() string {
				resp, err := noFollow.PostForm(f.url+pathLogin, url.Values{"request": {request}, "username": {"Иванова Мария"}, "password": {"верный"}})
				if err != nil {
					return err.Error()
				}
				resp.Body.Close()
				loc, _ := url.Parse(resp.Header.Get("Location"))
				if resp.StatusCode != http.StatusFound || loc.Query().Get("code") == "" {
					return fmt.Sprint("status ", resp.StatusCode)
				}
				return loc.Query().Get("code")
			}
			codes := make(chan string, 2)
			if concurrent {
				go func() { codes <- submit() }()
				go func() { codes <- submit() }()
			} else {
				codes <- submit()
				codes <- submit()
			}
			exchanged := 0
			for _, code := range []string{<-codes, <-codes} {
				_, err := gatewaytest.Token(context.Background(), f.url+pathToken, url.Values{
					"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {gatewaytest.RedirectURI},
					"client_id": {clientID}, "code_verifier": {verifier},
				})
				if err == nil {
					exchanged++
				}
			}
			if exchanged != 1 {
				t.Errorf("codes exchanged: %d, want 1", exchanged)
			}
		})
	}
}

// TestAuthServerPageOfAnotherUser: a page someone already signed in on does
// not let another user in.
func TestAuthServerPageOfAnotherUser(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария", "Петров Олег")
	clientID := registerClient(t, f, gatewaytest.RedirectURI)
	request := openSignInPage(t, f, clientID, strings.Repeat("v", 50))
	for _, c := range []struct {
		user   string
		status int
	}{{"Иванова Мария", http.StatusFound}, {"Петров Олег", http.StatusBadRequest}} {
		resp, err := noFollow.PostForm(f.url+pathLogin, url.Values{"request": {request}, "username": {c.user}, "password": {"верный"}})
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != c.status {
			t.Errorf("%s: status %d, want %d", c.user, resp.StatusCode, c.status)
		}
	}
}

// TestAuthServerCapsPendingSignIns: sign-in pages nobody finishes do not grow
// without end; they expire and make room.
func TestAuthServerCapsPendingSignIns(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	clientID := registerClient(t, f, gatewaytest.RedirectURI)
	f.as.mu.Lock()
	for i := range maxPendingLogins {
		id := fmt.Sprint("pending-", i)
		f.as.requests[id] = &loginRequest{ID: id, Expires: f.now().Add(loginRequestTTL)}
	}
	f.as.mu.Unlock()
	if status := authorizeStatus(t, f, clientID); status != http.StatusServiceUnavailable {
		t.Fatalf("over the cap: status %d, want 503", status)
	}
	f.advance(loginRequestTTL + time.Second)
	if status := authorizeStatus(t, f, clientID); status != http.StatusOK {
		t.Fatalf("after the pending ones expired: status %d, want 200", status)
	}
}

func authorizeStatus(t *testing.T, f *authFixture, clientID string) int {
	t.Helper()
	sum := sha256.Sum256([]byte(strings.Repeat("v", 50)))
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {gatewaytest.RedirectURI},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
	}
	resp, err := http.Get(f.url + pathAuthorize + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// TestAuthServerClientIDSurvivesRestart: Claude keeps its client id; a gateway
// restarted with the same key knows it, a forged or foreign one is refused.
func TestAuthServerClientIDSurvivesRestart(t *testing.T) {
	f := newAuthFixture(t)
	id := registerClient(t, f, gatewaytest.RedirectURI)
	restarted := NewAuthServer(f.url, f.url+"/mcp", testSecret, nil, nil, nil)
	if c, ok := restarted.client(id); !ok || len(c.RedirectURIs) != 1 || c.RedirectURIs[0] != gatewaytest.RedirectURI {
		t.Fatalf("restarted gateway: %+v, %v", c, ok)
	}
	foreign := NewAuthServer(f.url, f.url+"/mcp", []byte(strings.Repeat("x", MinKeyBytes)), nil, nil, nil)
	if _, ok := foreign.client(id); ok {
		t.Error("client id signed with another key accepted")
	}
	_, sig, _ := strings.Cut(id, ".")
	forged := base64.RawURLEncoding.EncodeToString([]byte(`{"r":["https://evil.example/cb"]}`)) + "." + sig
	if _, ok := restarted.client(forged); ok {
		t.Error("client id with a changed return address accepted")
	}
}

// TestAuthServerAnswersOnlyItsHost: a request under another host name (DNS
// rebinding of a hostile page to the loopback) gets nothing.
func TestAuthServerAnswersOnlyItsHost(t *testing.T) {
	f := newAuthFixture(t)
	for _, path := range []string{pathASMetadata, PathProtectedResource} {
		req, _ := http.NewRequest(http.MethodGet, f.url+path, nil)
		req.Host = "evil.example"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMisdirectedRequest {
			t.Errorf("%s under another host: status %d, want 421", path, resp.StatusCode)
		}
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
		name   string
		change map[string]string
		status int
		origin string // for a page with the form: the return origin form-action admits
	}{
		{name: "valid", status: http.StatusOK, origin: "http://127.0.0.1:9"},
		{name: "loopback on another port", change: map[string]string{"redirect_uri": "http://127.0.0.1:5555/callback"}, status: http.StatusOK, origin: "http://127.0.0.1:5555"},
		{name: "unknown client", change: map[string]string{"client_id": "нет"}, status: http.StatusBadRequest},
		{name: "foreign return address", change: map[string]string{"redirect_uri": "https://evil.example/cb"}, status: http.StatusBadRequest},
		{name: "loopback on another path", change: map[string]string{"redirect_uri": "http://127.0.0.1:9/other"}, status: http.StatusBadRequest},
		{name: "no PKCE", change: map[string]string{"code_challenge": ""}, status: http.StatusBadRequest},
		{name: "short PKCE challenge", change: map[string]string{"code_challenge": "abc"}, status: http.StatusBadRequest},
		{name: "plain PKCE", change: map[string]string{"code_challenge_method": "plain"}, status: http.StatusBadRequest},
		{name: "token response", change: map[string]string{"response_type": "token"}, status: http.StatusBadRequest},
		{name: "another resource", change: map[string]string{"resource": "https://other.example/mcp"}, status: http.StatusBadRequest},
		{name: "long state", change: map[string]string{"state": strings.Repeat("s", maxStateLen+1)}, status: http.StatusBadRequest},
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
			page, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != c.status {
				t.Fatalf("status %d, want %d: %s", resp.StatusCode, c.status, page)
			}
			// Nothing goes to the return address but a code: with open
			// registration an error redirect is an open redirect.
			if loc := resp.Header.Get("Location"); loc != "" {
				t.Errorf("redirect to %s", loc)
			}
			if c.origin == "" {
				return
			}
			csp := resp.Header.Get("Content-Security-Policy")
			if !strings.Contains(csp, "form-action 'self' "+c.origin) {
				t.Errorf("CSP %q does not admit the return to %s", csp, c.origin)
			}
			if !strings.Contains(csp, "script-src "+loginScriptHash) || !strings.Contains(string(page), "<script>") {
				t.Errorf("the script of the page is not admitted by its hash: CSP %q", csp)
			}
			if !strings.Contains(string(page), "вернётся в Claude на этом компьютере") {
				t.Error("the page does not say the return is to this computer")
			}
		})
	}

	// A return address beyond this computer is named on the page.
	web := registerClient(t, f, "https://claude.ai/api/mcp/auth_callback")
	q := url.Values{}
	for k, v := range good {
		q[k] = v
	}
	q.Set("client_id", web)
	q.Set("redirect_uri", "https://claude.ai/api/mcp/auth_callback")
	resp, err := http.Get(f.url + pathAuthorize + "?" + q.Encode())
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(page), "вернётся на claude.ai") {
		t.Errorf("the page does not name the return host: %s", page)
	}
}

// TestLoginPageScriptHashMatchesThePage: the hash in the CSP is the hash of
// the script as the browser gets it from the template.
func TestLoginPageScriptHashMatchesThePage(t *testing.T) {
	var buf bytes.Buffer
	if err := loginPage.Execute(&buf, pageData{Request: "r", Action: pathLogin}); err != nil {
		t.Fatal(err)
	}
	page := buf.String()
	start, end := strings.Index(page, "<script>"), strings.Index(page, "</script>")
	if start < 0 || end < start {
		t.Fatalf("no script on the page: %s", page)
	}
	sum := sha256.Sum256([]byte(page[start+len("<script>") : end]))
	if got := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; got != loginScriptHash {
		t.Errorf("hash of the rendered script %s, CSP has %s", got, loginScriptHash)
	}
}

func TestAuthServerCodeExchangeRefusals(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	clientID := registerClient(t, f, gatewaytest.RedirectURI)
	verifier := strings.Repeat("v", 50)
	code := authorizeAndSignIn(t, f, clientID, verifier)
	exchange := func(code, redirect, verifier string) (gatewaytest.Tokens, error) {
		return gatewaytest.Token(context.Background(), f.url+pathToken, url.Values{
			"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {redirect},
			"client_id": {clientID}, "code_verifier": {verifier},
		})
	}
	if _, err := exchange(code, gatewaytest.RedirectURI, strings.Repeat("w", 50)); !isStatus(err, http.StatusBadRequest) {
		t.Fatalf("wrong verifier: %v", err)
	}
	if _, err := exchange(code, gatewaytest.RedirectURI, verifier); err == nil {
		t.Fatal("a code was exchanged after a failed try")
	}

	code = authorizeAndSignIn(t, f, clientID, verifier)
	if _, err := exchange(code, "http://127.0.0.1:9/other", verifier); err == nil {
		t.Fatal("code exchanged for another return address")
	}
	code = authorizeAndSignIn(t, f, clientID, verifier)
	f.advance(codeTTL + time.Second)
	if _, err := exchange(code, gatewaytest.RedirectURI, verifier); err == nil {
		t.Fatal("stale code exchanged")
	}
	code = authorizeAndSignIn(t, f, clientID, verifier)
	tok, err := exchange(code, gatewaytest.RedirectURI, verifier)
	if err != nil {
		t.Fatalf("valid exchange: %v", err)
	}
	if _, err := exchange(code, gatewaytest.RedirectURI, verifier); err == nil {
		t.Fatal("code exchanged twice")
	}
	// The second try means the code was copied: the sign-in made of it ends.
	if status, _ := f.mcpAs(tok.Access); status != http.StatusUnauthorized {
		t.Errorf("work token of a code used twice: status %d, want 401", status)
	}
}

func TestAuthServerRegisterChecksReturnAddresses(t *testing.T) {
	f := newAuthFixture(t)
	many := []string{}
	for i := range maxRedirectURIs + 1 {
		many = append(many, fmt.Sprintf("http://localhost:%d/callback", 30000+i))
	}
	cases := []struct {
		name        string
		uris        []string
		contentType string
		status      int
	}{
		{name: "loopback", uris: []string{"http://localhost:33418/callback"}, status: http.StatusCreated},
		{name: "https", uris: []string{"https://claude.ai/api/mcp/auth_callback"}, status: http.StatusCreated},
		{name: "json with charset", uris: []string{"http://localhost:33418/callback"}, contentType: "application/json; charset=utf-8", status: http.StatusCreated},
		{name: "plain http", uris: []string{"http://evil.example/cb"}, status: http.StatusBadRequest},
		{name: "https of another site", uris: []string{"https://evil.example/cb"}, status: http.StatusBadRequest},
		{name: "another path of claude.ai", uris: []string{"https://claude.ai/other"}, status: http.StatusBadRequest},
		{name: "claude.ai and another site", uris: []string{"https://claude.ai/api/mcp/auth_callback", "https://evil.example/cb"}, status: http.StatusBadRequest},
		{name: "fragment", uris: []string{"https://claude.ai/cb#frag"}, status: http.StatusBadRequest},
		{name: "none", uris: nil, status: http.StatusBadRequest},
		{name: "too many", uris: many, status: http.StatusBadRequest},
		{name: "too long", uris: []string{"https://claude.ai/" + strings.Repeat("a", maxRedirectURILen)}, status: http.StatusBadRequest},
		{name: "not JSON by type (a form of another site)", uris: []string{"http://localhost:33418/callback"}, contentType: "text/plain", status: http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"redirect_uris": c.uris})
			contentType := c.contentType
			if contentType == "" {
				contentType = "application/json"
			}
			resp, err := http.Post(f.url+pathRegister, contentType, bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != c.status {
				t.Errorf("status %d, want %d", resp.StatusCode, c.status)
			}
		})
	}
}

// TestAuthServerAdmitsOnlyKnownReturnAddresses: the code of a sign-in goes
// only to the return addresses the gateway is told to admit (by default the
// one of Claude connectors) or to the loopback. Anyone can register a client,
// and a client of another site would get the code of whoever signed in by its
// link. A client id signed before the list was narrowed is refused as well.
func TestAuthServerAdmitsOnlyKnownReturnAddresses(t *testing.T) {
	f := newAuthFixture(t, "Иванова Мария")
	sum := sha256.Sum256([]byte(strings.Repeat("v", 50)))
	authorize := func(clientID, redirect string) *http.Response {
		t.Helper()
		q := url.Values{
			"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {redirect},
			"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		}
		resp, err := noFollow.Get(f.url + pathAuthorize + "?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp
	}
	const foreign = "https://evil.example/cb"
	earlier := f.as.clientID(clientInfo{RedirectURIs: []string{foreign}, Name: "Claude"})
	if resp := authorize(earlier, foreign); resp.StatusCode != http.StatusBadRequest || resp.Header.Get("Location") != "" {
		t.Errorf("client of another site: status %d, redirect %q; want 400 and no redirect", resp.StatusCode, resp.Header.Get("Location"))
	}
	claude := registerClient(t, f, "https://claude.ai/api/mcp/auth_callback")
	if resp := authorize(claude, "https://claude.ai/api/mcp/auth_callback"); resp.StatusCode != http.StatusOK {
		t.Errorf("client of Claude: status %d, want 200", resp.StatusCode)
	}

	// The list is the gateway's to set.
	f.as.RedirectURIs = []string{"https://corp.example/callback"}
	register := func(redirect string) int {
		t.Helper()
		resp, err := http.Post(f.url+pathRegister, "application/json", strings.NewReader(`{"redirect_uris":["`+redirect+`"]}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := register("https://corp.example/callback"); status != http.StatusCreated {
		t.Errorf("address of the list: status %d, want 201", status)
	}
	if status := register("https://claude.ai/api/mcp/auth_callback"); status != http.StatusBadRequest {
		t.Errorf("address off the list: status %d, want 400", status)
	}
	if status := register(gatewaytest.RedirectURI); status != http.StatusCreated {
		t.Errorf("loopback: status %d, want 201", status)
	}
	if resp := authorize(claude, "https://claude.ai/api/mcp/auth_callback"); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("client registered before the list changed: status %d, want 400", resp.StatusCode)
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

// openSignInPage opens the sign-in page and returns the id of its request.
func openSignInPage(t *testing.T, f *authFixture, clientID, verifier string) string {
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
	return string(m[1])
}

// authorizeAndSignIn runs the browser part for Иванова and returns the code.
func authorizeAndSignIn(t *testing.T, f *authFixture, clientID, verifier string) string {
	t.Helper()
	request := openSignInPage(t, f, clientID, verifier)
	resp, err := noFollow.PostForm(f.url+pathLogin, url.Values{"request": {request}, "username": {"Иванова Мария"}, "password": {"верный"}})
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
