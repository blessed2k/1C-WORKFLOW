package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

// Lifetimes of what the authorization server hands out.
const (
	// AccessTokenTTL is how long a work token lives.
	AccessTokenTTL = time.Hour
	// GrantTTL is how long one sign-in lasts: a refresh token renews the work
	// token, but never past this time from the sign-in, then the browser again.
	GrantTTL = 24 * time.Hour
	// codeTTL is how long an authorization code waits to be exchanged; a used
	// code is remembered as long, so that a second use is caught.
	codeTTL = 5 * time.Minute
	// loginRequestTTL is how long the sign-in page of one authorization stays valid.
	loginRequestTTL = 15 * time.Minute
)

// Limits of what a client may make the gateway keep: the client id carries
// the registration, a pending sign-in keeps the authorization request.
const (
	maxPendingLogins   = 1000
	maxRedirectURIs    = 5
	maxRedirectURILen  = 512
	maxClientNameRunes = 100
	maxStateLen        = 512
)

// DefaultRedirectURI is the return address of Claude connectors (claude.ai
// and the Claude apps), the one https address a client may have unless the
// gateway is told otherwise.
const DefaultRedirectURI = "https://claude.ai/api/mcp/auth_callback"

// Errors of a sign-in check (CheckLogin).
var (
	// ErrBadCredentials: 1C did not accept the user name and password.
	ErrBadCredentials = errors.New("неверное имя пользователя или пароль 1С")
	// ErrNoAccess: the password is right but the user may not come in through
	// the gateway; the error that wraps it says why.
	ErrNoAccess = errors.New("нет доступа к 1С через шлюз")
)

// CheckLogin checks a 1C user name and password and then that the gateway can
// act for that user (the JWT of the user is accepted). It returns
// ErrBadCredentials; an error wrapping ErrNoAccess, whose text the user sees;
// or another error (1C did not answer), whose text goes to the journal only.
// The password must not outlive the call.
type CheckLogin func(ctx context.Context, user, password string) error

// AuthServer is the OAuth 2.1 authorization server of the gateway, as MCP
// clients (Claude Code, Claude connectors) expect it: protected resource and
// authorization server metadata, dynamic client registration, authorization
// code with PKCE S256 behind a sign-in page with the 1C user name and password,
// refresh token rotation with reuse detection, revocation. Tokens live in
// memory: a restart of the gateway revokes all of them, while registered
// clients stay valid (the client id carries the registration, signed). A user
// removed from the allowlist loses access on the next request.
type AuthServer struct {
	// Issuer is the public base URL of the gateway (no trailing slash).
	Issuer string
	// Resource is the URL of the MCP endpoint the tokens are for.
	Resource string
	// RedirectURIs are the https return addresses a client may have; the
	// loopback over http is admitted besides (native clients such as Claude
	// Code). Registration is open to anyone, so without the list a client of
	// another site would get the code of whoever signed in by its link.
	RedirectURIs []string

	allow     *Allowlist
	check     CheckLogin
	journal   *Journal
	now       func() time.Time
	pause     func(ctx context.Context, d time.Duration) // holds a refused sign-in back
	clientKey []byte                                     // signs client ids
	guard     *loginGuard                                // refused sign-ins per name

	mu       sync.Mutex
	requests map[string]*loginRequest // pending sign-ins by id
	codes    map[string]*authCode     // by hash of the code
	access   map[string]string        // grant id by hash of the work token
	grants   map[string]*grant        // by id
}

// clientInfo is what a client registered. The client id is this, signed: the
// gateway keeps nothing per client.
type clientInfo struct {
	RedirectURIs []string `json:"r"`
	Name         string   `json:"n,omitempty"`
}

type loginRequest struct {
	ID            string
	ClientID      string
	ClientName    string
	RedirectURI   string
	State         string
	CodeChallenge string
	Expires       time.Time
	user          string // who signed in on the page; empty while nobody did
	codeHash      string // hash of the code the page handed out last
}

type authCode struct {
	ClientID      string
	ClientName    string
	RedirectURI   string
	CodeChallenge string
	User          string
	SignedIn      time.Time
	Expires       time.Time
	grant         string // set once exchanged: a second try revokes that sign-in
}

// grant is one sign-in of a user from one client. It has one live work token
// and one live refresh token; the refresh token is "<grant id>.<secret>", so
// an older one of a live grant is told from an unknown one.
type grant struct {
	ID            string
	User          string
	ClientID      string
	ClientName    string
	Expires       time.Time
	access        string // hash of the live work token
	accessExpires time.Time
	refresh       string // hash of the live refresh token
}

// NewAuthServer returns the authorization server for issuer (public base URL
// of the gateway) and the MCP endpoint resource. secret signs client ids: with
// the same secret, clients registered before a restart stay valid.
func NewAuthServer(issuer, resource string, secret []byte, allow *Allowlist, check CheckLogin, journal *Journal) *AuthServer {
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte("mcp1c gateway client id"))
	return &AuthServer{
		Issuer:       strings.TrimRight(issuer, "/"),
		Resource:     resource,
		RedirectURIs: []string{DefaultRedirectURI},

		allow:     allow,
		check:     check,
		journal:   journal,
		now:       time.Now,
		pause:     sleepCtx,
		clientKey: mac.Sum(nil),
		guard:     newLoginGuard(),
		requests:  make(map[string]*loginRequest),
		codes:     make(map[string]*authCode),
		access:    make(map[string]string),
		grants:    make(map[string]*grant),
	}
}

// Paths of the endpoints, relative to Issuer.
const (
	PathProtectedResource = "/.well-known/oauth-protected-resource"
	pathASMetadata        = "/.well-known/oauth-authorization-server"
	pathRegister          = "/oauth/register"
	pathAuthorize         = "/oauth/authorize"
	pathLogin             = "/oauth/login"
	pathToken             = "/oauth/token"
	pathRevoke            = "/oauth/revoke"
)

// ResourceMetadataURL is the URL a 401 of the MCP endpoint points clients to.
func (s *AuthServer) ResourceMetadataURL() string {
	return s.Issuer + PathProtectedResource + resourcePath(s.Resource)
}

// resourcePath is the path of the resource URL, for the path-suffixed form of
// the protected resource metadata (RFC 9728, section 3.1).
func resourcePath(resource string) string {
	u, err := url.Parse(resource)
	if err != nil || u.Path == "/" {
		return ""
	}
	return u.Path
}

// Register adds the endpoints of the authorization server to mux.
func (s *AuthServer) Register(mux *http.ServeMux) {
	prm := s.sameHost(auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               s.Resource,
		AuthorizationServers:   []string{s.Issuer},
		BearerMethodsSupported: []string{"header"},
	}))
	mux.Handle(PathProtectedResource, prm)
	if p := resourcePath(s.Resource); p != "" {
		mux.Handle(PathProtectedResource+p, prm)
	}
	for pattern, h := range map[string]http.HandlerFunc{
		"GET " + pathASMetadata: s.serveMetadata,
		"POST " + pathRegister:  s.serveRegister,
		"GET " + pathAuthorize:  s.serveAuthorize,
		"POST " + pathLogin:     s.serveLogin,
		"POST " + pathToken:     s.serveToken,
		"POST " + pathRevoke:    s.serveRevoke,
	} {
		mux.Handle(pattern, s.sameHost(h))
	}
}

// sameHost answers only requests to the address the gateway is published at:
// a page of another site whose name resolves to the loopback (DNS rebinding)
// gets nothing. The MCP endpoint has the same guard in go-sdk.
func (s *AuthServer) sameHost(h http.Handler) http.Handler {
	want := ""
	if u, err := url.Parse(s.Issuer); err == nil {
		want = u.Host
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Host, want) {
			http.Error(w, "Шлюз отвечает только по адресу "+s.Issuer+": подключите его в Claude по этому адресу.", http.StatusMisdirectedRequest)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *AuthServer) serveMetadata(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                         s.Issuer,
		"authorization_endpoint":                         s.Issuer + pathAuthorize,
		"token_endpoint":                                 s.Issuer + pathToken,
		"registration_endpoint":                          s.Issuer + pathRegister,
		"revocation_endpoint":                            s.Issuer + pathRevoke,
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"none"},
		"revocation_endpoint_auth_methods_supported":     []string{"none"},
		"authorization_response_iss_parameter_supported": true,
	})
}

// serveRegister is dynamic client registration (RFC 7591). Every client is a
// public one: the gateway answers token_endpoint_auth_method none whatever was
// asked, and PKCE stands in for a secret. Nothing is kept: the client id is
// the registration, signed.
func (s *AuthServer) serveRegister(w http.ResponseWriter, r *http.Request) {
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "Content-Type must be application/json")
		return
	}
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "the body is not JSON")
		return
	}
	if len(in.RedirectURIs) == 0 || len(in.RedirectURIs) > maxRedirectURIs {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "1 to 5 redirect_uris are accepted")
		return
	}
	for _, u := range in.RedirectURIs {
		if !s.redirectAdmitted(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "a redirect_uri must be http on the loopback or one of: "+strings.Join(s.RedirectURIs, ", "))
			return
		}
	}
	c := clientInfo{RedirectURIs: in.RedirectURIs, Name: in.ClientName}
	if utf8.RuneCountInString(c.Name) > maxClientNameRunes {
		c.Name = string([]rune(c.Name)[:maxClientNameRunes])
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  s.clientID(c),
		"client_id_issued_at":        s.now().Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

func (s *AuthServer) clientID(c clientInfo) string {
	payload, _ := json.Marshal(c)
	p := base64.RawURLEncoding.EncodeToString(payload)
	return p + "." + s.signClient(p)
}

func (s *AuthServer) signClient(p string) string {
	mac := hmac.New(sha256.New, s.clientKey)
	mac.Write([]byte(p))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// client reads a client id; ok is false for an id this gateway did not issue.
func (s *AuthServer) client(id string) (clientInfo, bool) {
	p, sig, found := strings.Cut(id, ".")
	if !found || !hmac.Equal([]byte(sig), []byte(s.signClient(p))) {
		return clientInfo{}, false
	}
	var c clientInfo
	payload, err := base64.RawURLEncoding.DecodeString(p)
	if err != nil || json.Unmarshal(payload, &c) != nil {
		return clientInfo{}, false
	}
	return c, true
}

// redirectAdmitted tells whether the gateway sends a code to raw at all: the
// loopback over http, or an https address of RedirectURIs.
func (s *AuthServer) redirectAdmitted(raw string) bool {
	if !validRedirectURI(raw) {
		return false
	}
	return strings.HasPrefix(raw, "http://") || slices.Contains(s.RedirectURIs, raw)
}

// validRedirectURI admits https and plain http to the loopback only (native
// clients such as Claude Code listen there).
func validRedirectURI(raw string) bool {
	if len(raw) > maxRedirectURILen {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return IsLoopbackHost(u.Hostname())
	}
	return false
}

// redirectAllowed matches a return address against the registered ones. A
// loopback address matches whatever its port: a native client may get another
// free port on every start (RFC 8252, section 7.3).
func redirectAllowed(registered []string, got string) bool {
	if slices.Contains(registered, got) {
		return true
	}
	g, err := url.Parse(got)
	if err != nil || !validRedirectURI(got) || g.Scheme != "http" {
		return false
	}
	for _, r := range registered {
		u, err := url.Parse(r)
		if err == nil && u.Scheme == "http" && u.Hostname() == g.Hostname() && u.Path == g.Path && u.RawQuery == g.RawQuery {
			return true
		}
	}
	return false
}

// IsLoopbackHost tells a host name or address of the loopback.
func IsLoopbackHost(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// serveAuthorize checks an authorization request and shows the sign-in page.
// Whatever is wrong with the request is shown on a page and never sent to the
// return address: registration is open to anyone, and an error redirect would
// let anyone bounce a browser through the gateway to any https site.
func (s *AuthServer) serveAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	c, ok := s.client(q.Get("client_id"))
	if !ok {
		s.page(w, http.StatusBadRequest, pageData{Error: "Шлюз не узнаёт это подключение Claude: скорее всего, у шлюза сменился ключ. Удалите шлюз из Claude и подключите заново (в Claude Code: claude mcp remove, затем claude mcp add)."})
		return
	}
	redirectURI := q.Get("redirect_uri")
	if !redirectAllowed(c.RedirectURIs, redirectURI) {
		s.page(w, http.StatusBadRequest, pageData{Error: "Адрес возврата не совпадает с зарегистрированным. Подключите шлюз в Claude заново."})
		return
	}
	// A client id signed before the list of return addresses was narrowed.
	if !s.redirectAdmitted(redirectURI) {
		s.page(w, http.StatusBadRequest, pageData{Error: "Шлюз не возвращает вход на этот адрес. Если вы открыли страницу по присланной ссылке, не входите; если подключали шлюз в Claude сами, обратитесь к администратору 1С."})
		return
	}
	var problem string
	switch {
	case q.Get("response_type") != "code":
		problem = "Claude просит вход неподдерживаемым способом (response_type)."
	case q.Get("code_challenge_method") != "S256" || !validChallenge(q.Get("code_challenge")):
		problem = "Claude просит вход без защиты PKCE S256."
	case q.Get("resource") != "" && !sameResource(q.Get("resource"), s.Resource):
		problem = "Claude просит доступ не к этому шлюзу."
	case len(q.Get("state")) > maxStateLen:
		problem = "Запрос входа слишком длинный (state)."
	}
	if problem != "" {
		s.page(w, http.StatusBadRequest, pageData{Error: problem + " Подключите шлюз в Claude заново."})
		return
	}
	req := &loginRequest{
		ID: randomID(), ClientID: q.Get("client_id"), ClientName: c.Name, RedirectURI: redirectURI,
		State: q.Get("state"), CodeChallenge: q.Get("code_challenge"), Expires: s.now().Add(loginRequestTTL),
	}
	s.mu.Lock()
	s.sweepLocked()
	full := len(s.requests) >= maxPendingLogins
	if !full {
		s.requests[req.ID] = req
	}
	s.mu.Unlock()
	if full {
		s.page(w, http.StatusServiceUnavailable, pageData{Error: "Слишком много незавершённых входов. Попробуйте через несколько минут."})
		return
	}
	s.page(w, http.StatusOK, req.form("", ""))
}

// validChallenge: an S256 code challenge is 43 characters of base64url
// (RFC 7636, section 4.2).
func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(c)
	return err == nil
}

// loginRefusedText is what the page says to a name outside the allowlist and
// to a wrong password alike: the page must not tell who is on the list. The
// journal keeps the cause.
const loginRefusedText = "Неверное имя пользователя или пароль 1С. Если имя и пароль верны, значит, вход через шлюз вам не открыт: обратитесь к администратору 1С."

// serveLogin takes the sign-in form: allowlist first (1C is not asked about a
// user who may not come in anyway), then the password and the JWT in 1C.
func (s *AuthServer) serveLogin(w http.ResponseWriter, r *http.Request) {
	start := s.now()
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		s.page(w, http.StatusBadRequest, pageData{Error: "Форма входа не прочиталась. Начните вход заново."})
		return
	}
	s.mu.Lock()
	req := s.requests[r.PostForm.Get("request")]
	if req != nil && s.now().After(req.Expires) {
		delete(s.requests, req.ID)
		req = nil
	}
	s.mu.Unlock()
	if req == nil {
		s.page(w, http.StatusBadRequest, pageData{Error: "Срок страницы входа истёк. Начните вход заново из Claude."})
		return
	}
	login := strings.TrimSpace(r.PostForm.Get("username"))
	password := r.PostForm.Get("password")
	again := func(status int, msg string) {
		s.page(w, status, req.form(msg, login))
	}
	if login == "" {
		again(http.StatusBadRequest, "Введите имя пользователя 1С.")
		return
	}
	user, ok := s.allow.Lookup(login)
	// Tries are counted under the name as typed, or as the allowlist spells it:
	// the name is one however it is typed on the page.
	key := guardKey(login)
	if ok {
		key = guardKey(user)
	}
	if wait := s.guard.begin(key, start); wait > 0 {
		s.journal.Write(Entry{Event: EventLoginDenied, User: login, Client: req.ClientName, Detail: "пауза после неудачных входов"})
		minutes := int((wait + time.Minute - 1) / time.Minute)
		again(http.StatusTooManyRequests, fmt.Sprintf("Слишком много неудачных попыток входа под этим именем. Подождите %d мин. и попробуйте снова.", minutes))
		return
	}
	// refused answers a wrong name and a wrong password alike, no sooner than
	// loginFailFloor after the form came. The try stays counted.
	refused := func() {
		s.pause(r.Context(), loginFailFloor-s.now().Sub(start))
		again(http.StatusUnauthorized, loginRefusedText)
	}
	if !ok {
		detail := "нет в списке допуска"
		if err := s.allow.Err(); err != nil {
			detail = err.Error()
		}
		s.journal.Write(Entry{Event: EventLoginDenied, User: login, Client: req.ClientName, Detail: detail})
		refused()
		return
	}
	if !s.guard.allowCheck(start) {
		s.guard.forgive(key)
		s.journal.Write(Entry{Event: EventLoginDenied, User: user, Client: req.ClientName, Detail: "общий потолок проверок пароля"})
		again(http.StatusTooManyRequests, "Сейчас слишком много попыток входа. Попробуйте через минуту.")
		return
	}
	if err := s.check(r.Context(), user, password); err != nil {
		s.journal.Write(Entry{Event: EventLoginDenied, User: user, Client: req.ClientName, Detail: err.Error()})
		switch {
		case errors.Is(err, ErrBadCredentials):
			refused()
		case errors.Is(err, ErrNoAccess):
			s.guard.forgive(key)
			again(http.StatusForbidden, sentence(err.Error()))
		default:
			s.guard.forgive(key)
			again(http.StatusBadGateway, "1С сейчас не отвечает. Попробуйте войти позже, а если не выйдет, напишите администратору 1С.")
		}
		return
	}
	s.guard.succeeded(key)

	// The form of one page sent again by the same user (a double click: the
	// browser drops the first answer and shows the second) gets a new code that
	// replaces the first one, so one code of the page is ever valid.
	code, now := randomID(), s.now()
	s.mu.Lock()
	ok = s.requests[req.ID] == req && (req.user == "" || req.user == user)
	if ok {
		delete(s.codes, req.codeHash)
		req.user, req.codeHash, req.Expires = user, hashToken(code), now.Add(codeTTL)
		s.codes[req.codeHash] = &authCode{
			ClientID: req.ClientID, ClientName: req.ClientName, RedirectURI: req.RedirectURI,
			CodeChallenge: req.CodeChallenge, User: user, SignedIn: now, Expires: now.Add(codeTTL),
		}
		s.sweepLocked()
	}
	s.mu.Unlock()
	if !ok {
		s.page(w, http.StatusBadRequest, pageData{Error: "На этой странице уже вошёл другой пользователь. Начните вход заново из Claude."})
		return
	}
	s.journal.Write(Entry{Event: EventLogin, User: user, Client: req.ClientName})
	http.Redirect(w, r, withQuery(req.RedirectURI, url.Values{"code": {code}, "state": {req.State}, "iss": {s.Issuer}}), http.StatusFound)
}

// serveToken exchanges a code (with its PKCE verifier) or a refresh token for
// a work token and a new refresh token; the used refresh token dies.
func (s *AuthServer) serveToken(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the form is not readable")
		return
	}
	f := r.PostForm
	switch f.Get("grant_type") {
	case "authorization_code":
		s.exchangeCode(w, f)
	case "refresh_token":
		s.exchangeRefresh(w, f)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "authorization_code and refresh_token are supported")
	}
}

// exchangeCode turns a code into the sign-in (grant) and its first tokens. A
// code is good for one try; a code tried after it was exchanged revokes the
// sign-in made of it (RFC 6749, section 4.1.2).
func (s *AuthServer) exchangeCode(w http.ResponseWriter, f url.Values) {
	key := hashToken(f.Get("code"))
	var answer map[string]any
	var fail, denied string
	s.mu.Lock()
	c := s.codes[key]
	switch {
	case c == nil || s.now().After(c.Expires):
		fail = "unknown or expired code"
	case c.grant != "":
		s.revokeGrantLocked(c.grant)
		delete(s.codes, key)
		fail, denied = "the code was used twice, the sign-in is revoked", "код входа использован повторно: вход отозван"
	case c.ClientID != f.Get("client_id") || c.RedirectURI != f.Get("redirect_uri") || !pkceMatches(f.Get("code_verifier"), c.CodeChallenge):
		delete(s.codes, key)
		fail = "the code was issued to another client or the code_verifier does not match"
	default:
		g := &grant{ID: randomID(), User: c.User, ClientID: c.ClientID, ClientName: c.ClientName, Expires: c.SignedIn.Add(GrantTTL)}
		s.grants[g.ID] = g
		c.grant = g.ID
		answer = s.issueLocked(g)
	}
	s.mu.Unlock()
	if denied != "" {
		s.journal.Write(Entry{Event: EventAccessDenied, User: c.User, Client: c.ClientName, Detail: denied})
	}
	writeTokenAnswer(w, answer, fail)
}

// exchangeRefresh renews the tokens of a sign-in. A refresh token of a live
// sign-in that is not its latest one was used twice, by the client and by
// whoever copied it, and the sign-in is revoked (RFC 9700, section 4.14.2).
func (s *AuthServer) exchangeRefresh(w http.ResponseWriter, f url.Values) {
	raw := f.Get("refresh_token")
	grantID, _, _ := strings.Cut(raw, ".")
	s.mu.Lock()
	g := s.grants[grantID]
	s.mu.Unlock()
	if g == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "unknown refresh token, sign in again")
		return
	}
	if _, ok := s.allow.Lookup(g.User); !ok {
		s.mu.Lock()
		s.revokeGrantLocked(g.ID)
		s.mu.Unlock()
		s.journal.Write(Entry{Event: EventAccessDenied, User: g.User, Client: g.ClientName, Detail: "продление: нет в списке допуска"})
		oauthError(w, http.StatusBadRequest, "invalid_grant", "the user may not use the gateway any more")
		return
	}
	var answer map[string]any
	var fail, denied string
	s.mu.Lock()
	switch {
	case s.grants[g.ID] != g || s.now().After(g.Expires):
		fail = "the sign-in has ended, sign in again"
	case !sameHash(raw, g.refresh):
		s.revokeGrantLocked(g.ID)
		fail, denied = "the refresh token was used twice, the sign-in is revoked", "повторное продление старым токеном: вход отозван"
	case g.ClientID != f.Get("client_id"):
		s.revokeGrantLocked(g.ID)
		fail, denied = "the refresh token belongs to another client, the sign-in is revoked", "продление от чужого клиента: вход отозван"
	default:
		answer = s.issueLocked(g)
	}
	s.mu.Unlock()
	if denied != "" {
		s.journal.Write(Entry{Event: EventAccessDenied, User: g.User, Client: g.ClientName, Detail: denied})
	}
	writeTokenAnswer(w, answer, fail)
}

// issueLocked hands out a new work token and refresh token of grant g; the
// previous ones die. Neither outlives the grant.
func (s *AuthServer) issueLocked(g *grant) map[string]any {
	now := s.now()
	delete(s.access, g.access)
	access, refresh := randomID(), g.ID+"."+randomID()
	g.access, g.accessExpires = hashToken(access), minTime(now.Add(AccessTokenTTL), g.Expires)
	g.refresh = hashToken(refresh)
	s.access[g.access] = g.ID
	return map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(g.accessExpires.Sub(now).Seconds()),
		"refresh_token": refresh,
	}
}

func writeTokenAnswer(w http.ResponseWriter, answer map[string]any, fail string) {
	if answer == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", fail)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, answer)
}

// serveRevoke gives up a token (RFC 7009): the whole sign-in it belongs to is
// revoked. An unknown token is not an error.
func (s *AuthServer) serveRevoke(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "the form is not readable")
		return
	}
	raw := r.PostForm.Get("token")
	grantID, _, _ := strings.Cut(raw, ".")
	s.mu.Lock()
	if id := s.access[hashToken(raw)]; id != "" {
		s.revokeGrantLocked(id)
	} else if g := s.grants[grantID]; g != nil && sameHash(raw, g.refresh) {
		s.revokeGrantLocked(g.ID)
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// Verify is the token verifier of the MCP endpoint: a live work token of a
// user who is still on the allowlist. UserID is the 1C user name.
func (s *AuthServer) Verify(_ context.Context, raw string, _ *http.Request) (*auth.TokenInfo, error) {
	s.mu.Lock()
	g := s.grants[s.access[hashToken(raw)]]
	var info auth.TokenInfo
	live := g != nil && !s.now().After(g.accessExpires)
	if live {
		info = auth.TokenInfo{UserID: g.User, Expiration: g.accessExpires}
	}
	s.mu.Unlock()
	if !live {
		return nil, auth.ErrInvalidToken
	}
	if _, ok := s.allow.Lookup(info.UserID); !ok {
		s.mu.Lock()
		s.revokeGrantLocked(g.ID)
		s.mu.Unlock()
		s.journal.Write(Entry{Event: EventAccessDenied, User: info.UserID, Client: g.ClientName, Detail: "нет в списке допуска"})
		return nil, auth.ErrInvalidToken
	}
	return &info, nil
}

func (s *AuthServer) revokeGrantLocked(id string) {
	if g := s.grants[id]; g != nil {
		delete(s.access, g.access)
		delete(s.grants, id)
	}
}

// sweepLocked drops what has expired; it runs whenever a sign-in adds a
// pending request or a code.
func (s *AuthServer) sweepLocked() {
	now := s.now()
	for k, r := range s.requests {
		if now.After(r.Expires) {
			delete(s.requests, k)
		}
	}
	for k, c := range s.codes {
		if now.After(c.Expires) {
			delete(s.codes, k)
		}
	}
	for id, g := range s.grants {
		if now.After(g.Expires) {
			s.revokeGrantLocked(id)
		}
	}
}

// pkceMatches checks the S256 code challenge (RFC 7636, section 4.6).
func pkceMatches(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	got := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(got), []byte(challenge)) == 1
}

// sameResource compares resource URLs without regard to a trailing slash.
func sameResource(a, b string) bool {
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// hashToken is the key under which a token is kept: the gateway never holds a
// usable token, and a lookup by hash does not leak timing about the token.
func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// sameHash tells whether raw is the token whose hash is want.
func sameHash(raw, want string) bool {
	return subtle.ConstantTimeCompare([]byte(hashToken(raw)), []byte(want)) == 1
}

// randomID is 32 random bytes, base64url.
func randomID() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

// sentence makes an error text a sentence for the page.
func sentence(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToUpper(r)) + s[n:] + "."
}

func withQuery(raw string, v url.Values) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	for k, vals := range v {
		if len(vals) > 0 && vals[0] != "" {
			q.Set(k, vals[0])
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// oauthError answers a protocol error; error_description is ASCII by
// RFC 6749, section 5.2, so it is in English.
func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

//go:embed login.html
var loginHTML string

var loginPage = template.Must(template.New("login").Parse(loginHTML))

// loginScriptHash admits the one inline script of the sign-in page (it locks
// the button while 1C checks the password) by its hash in the CSP.
var loginScriptHash = func() string {
	start, end := strings.Index(loginHTML, "<script>"), strings.Index(loginHTML, "</script>")
	if start < 0 || end < start {
		panic("login.html: no <script>")
	}
	sum := sha256.Sum256([]byte(loginHTML[start+len("<script>") : end]))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}()

type pageData struct {
	Request     string
	Client      string
	Username    string
	Error       string
	Action      string
	ReturnTo    string // host the browser goes back to after the sign-in
	ReturnLocal bool   // ReturnTo is this computer: a native client such as Claude Code

	returnURI string // the form may lead there (form-action)
}

// form is the sign-in page of r with msg and the user name typed before.
func (r *loginRequest) form(msg, username string) pageData {
	d := pageData{Request: r.ID, Client: r.ClientName, Username: username, Error: msg, returnURI: r.RedirectURI}
	if u, err := url.Parse(r.RedirectURI); err == nil {
		d.ReturnTo, d.ReturnLocal = u.Host, IsLoopbackHost(u.Hostname())
	}
	return d
}

// page shows the sign-in page. form-action names the return address as well:
// browsers apply it to the redirect that follows the form, and without it the
// sign-in would stop on the gateway page.
func (s *AuthServer) page(w http.ResponseWriter, status int, d pageData) {
	d.Action = pathLogin
	formAction := "'self'"
	if u, err := url.Parse(d.returnURI); err == nil && u.Host != "" {
		formAction += " " + u.Scheme + "://" + u.Host
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; script-src "+loginScriptHash+"; form-action "+formAction)
	w.WriteHeader(status)
	_ = loginPage.Execute(w, d)
}
