package gateway

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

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
	// codeTTL is how long an authorization code waits to be exchanged.
	codeTTL = 5 * time.Minute
	// loginRequestTTL is how long the sign-in page of one authorization stays valid.
	loginRequestTTL = 15 * time.Minute
	// maxClients caps dynamically registered clients kept in memory.
	maxClients = 1000
)

// Errors of a sign-in check (CheckLogin).
var (
	// ErrBadCredentials: 1C did not accept the user name and password.
	ErrBadCredentials = errors.New("неверное имя пользователя или пароль 1С")
	// ErrNoAccess: the password is right but the user may not use the connector.
	ErrNoAccess = errors.New("у пользователя 1С нет доступа к коннектору MCP")
)

// CheckLogin checks a 1C user name and password and then that the gateway can
// act for that user (the JWT of the user is accepted). It returns
// ErrBadCredentials, ErrNoAccess, or another error whose text the user may see.
// The password must not outlive the call.
type CheckLogin func(ctx context.Context, user, password string) error

// AuthServer is the OAuth 2.1 authorization server of the gateway, as MCP
// clients (Claude Code, Claude connectors) expect it: protected resource and
// authorization server metadata, dynamic client registration, authorization
// code with PKCE S256 behind a sign-in page with the 1C user name and password,
// refresh token rotation, revocation. Tokens live in memory: a restart of the
// gateway revokes all of them. A user removed from the allowlist loses access
// on the next request.
type AuthServer struct {
	// Issuer is the public base URL of the gateway (no trailing slash).
	Issuer string
	// Resource is the URL of the MCP endpoint the tokens are for.
	Resource string

	allow   *Allowlist
	check   CheckLogin
	journal *Journal
	now     func() time.Time

	mu       sync.Mutex
	clients  map[string]*client
	requests map[string]*loginRequest // pending sign-ins by id
	codes    map[string]*authCode     // by hash of the code
	access   map[string]*token        // by hash of the token
	refresh  map[string]*token        // by hash of the token
	grants   map[string]*grant        // by id
}

type client struct {
	ID           string
	RedirectURIs []string
	Name         string
	Created      time.Time
}

type loginRequest struct {
	ID            string
	ClientID      string
	RedirectURI   string
	State         string
	CodeChallenge string
	Expires       time.Time
}

type authCode struct {
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	GrantID       string
	Expires       time.Time
}

// grant is one sign-in of a user from one client; its tokens die with it.
type grant struct {
	ID       string
	User     string
	ClientID string
	Expires  time.Time
}

type token struct {
	GrantID string
	Expires time.Time
}

// NewAuthServer returns the authorization server for issuer (public base URL
// of the gateway) and the MCP endpoint resource.
func NewAuthServer(issuer, resource string, allow *Allowlist, check CheckLogin, journal *Journal) *AuthServer {
	return &AuthServer{
		Issuer:   strings.TrimRight(issuer, "/"),
		Resource: resource,
		allow:    allow,
		check:    check,
		journal:  journal,
		now:      time.Now,
		clients:  make(map[string]*client),
		requests: make(map[string]*loginRequest),
		codes:    make(map[string]*authCode),
		access:   make(map[string]*token),
		refresh:  make(map[string]*token),
		grants:   make(map[string]*grant),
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
	prm := auth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
		Resource:               s.Resource,
		AuthorizationServers:   []string{s.Issuer},
		BearerMethodsSupported: []string{"header"},
	})
	mux.Handle(PathProtectedResource, prm)
	if p := resourcePath(s.Resource); p != "" {
		mux.Handle(PathProtectedResource+p, prm)
	}
	mux.HandleFunc(pathASMetadata, s.serveMetadata)
	mux.HandleFunc(pathRegister, s.serveRegister)
	mux.HandleFunc(pathAuthorize, s.serveAuthorize)
	mux.HandleFunc(pathLogin, s.serveLogin)
	mux.HandleFunc(pathToken, s.serveToken)
	mux.HandleFunc(pathRevoke, s.serveRevoke)
}

func (s *AuthServer) serveMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                     s.Issuer,
		"authorization_endpoint":                     s.Issuer + pathAuthorize,
		"token_endpoint":                             s.Issuer + pathToken,
		"registration_endpoint":                      s.Issuer + pathRegister,
		"revocation_endpoint":                        s.Issuer + pathRevoke,
		"response_types_supported":                   []string{"code"},
		"grant_types_supported":                      []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":           []string{"S256"},
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"revocation_endpoint_auth_methods_supported": []string{"none"},
	})
}

// serveRegister is dynamic client registration (RFC 7591). Every client is a
// public one: the gateway answers token_endpoint_auth_method none whatever was
// asked, and PKCE stands in for a secret.
func (s *AuthServer) serveRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var in struct {
		RedirectURIs []string `json:"redirect_uris"`
		ClientName   string   `json:"client_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_client_metadata", "тело запроса не JSON")
		return
	}
	if len(in.RedirectURIs) == 0 {
		oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "нет redirect_uris")
		return
	}
	for _, u := range in.RedirectURIs {
		if !validRedirectURI(u) {
			oauthError(w, http.StatusBadRequest, "invalid_redirect_uri", "адрес возврата должен быть https или http на localhost: "+u)
			return
		}
	}
	c := &client{ID: randomID(), RedirectURIs: in.RedirectURIs, Name: in.ClientName, Created: s.now()}
	s.mu.Lock()
	s.sweepLocked()
	if len(s.clients) >= maxClients {
		s.dropOldestClientLocked()
	}
	s.clients[c.ID] = c
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  c.ID,
		"client_id_issued_at":        c.Created.Unix(),
		"client_name":                c.Name,
		"redirect_uris":              c.RedirectURIs,
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
	})
}

// validRedirectURI admits https and plain http to the loopback only (native
// clients such as Claude Code listen there).
func validRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" || u.Host == "" {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		h := u.Hostname()
		return h == "localhost" || h == "127.0.0.1" || h == "::1"
	}
	return false
}

// serveAuthorize checks an authorization request and shows the sign-in page.
// A request whose client or return address cannot be trusted gets an error
// page, not a redirect: sending the browser to an unchecked address is the
// open redirect RFC 6749 section 4.1.2.1 forbids.
func (s *AuthServer) serveAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	clientID, redirectURI := q.Get("client_id"), q.Get("redirect_uri")
	s.mu.Lock()
	c := s.clients[clientID]
	s.mu.Unlock()
	if c == nil {
		s.page(w, http.StatusBadRequest, pageData{Error: "Клиент не зарегистрирован в шлюзе. Подключите шлюз в Claude заново."})
		return
	}
	if !contains(c.RedirectURIs, redirectURI) {
		s.page(w, http.StatusBadRequest, pageData{Error: "Адрес возврата не совпадает с зарегистрированным. Подключите шлюз в Claude заново."})
		return
	}
	fail := func(code, desc string) {
		http.Redirect(w, r, withQuery(redirectURI, url.Values{"error": {code}, "error_description": {desc}, "state": {q.Get("state")}}), http.StatusFound)
	}
	switch {
	case q.Get("response_type") != "code":
		fail("unsupported_response_type", "поддерживается только response_type=code")
		return
	case q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256":
		fail("invalid_request", "нужен PKCE с методом S256")
		return
	case q.Get("resource") != "" && !sameResource(q.Get("resource"), s.Resource):
		fail("invalid_target", "токены этого шлюза выдаются только для "+s.Resource)
		return
	}
	req := &loginRequest{
		ID: randomID(), ClientID: clientID, RedirectURI: redirectURI, State: q.Get("state"),
		CodeChallenge: q.Get("code_challenge"), Expires: s.now().Add(loginRequestTTL),
	}
	s.mu.Lock()
	s.sweepLocked()
	s.requests[req.ID] = req
	s.mu.Unlock()
	s.page(w, http.StatusOK, pageData{Request: req.ID, Client: c.Name})
}

// serveLogin takes the sign-in form: allowlist first (1C is not asked about a
// user who may not come in anyway), then the password and the JWT in 1C.
func (s *AuthServer) serveLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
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
		s.page(w, status, pageData{Request: req.ID, Error: msg, Username: login})
	}
	user, ok := s.allow.Lookup(login)
	if !ok {
		s.journal.Write(Entry{Event: EventLoginDenied, User: login, Client: req.ClientID, Detail: "нет в списке допуска"})
		again(http.StatusForbidden, "Входить через шлюз этому пользователю не разрешено. Обратитесь к администратору 1С.")
		return
	}
	if err := s.check(r.Context(), user, password); err != nil {
		s.journal.Write(Entry{Event: EventLoginDenied, User: user, Client: req.ClientID, Detail: err.Error()})
		switch {
		case errors.Is(err, ErrBadCredentials):
			again(http.StatusUnauthorized, "Неверное имя пользователя или пароль 1С.")
		default:
			again(http.StatusForbidden, err.Error())
		}
		return
	}

	g := &grant{ID: randomID(), User: user, ClientID: req.ClientID, Expires: s.now().Add(GrantTTL)}
	code := randomID()
	s.mu.Lock()
	delete(s.requests, req.ID)
	s.grants[g.ID] = g
	s.codes[hashToken(code)] = &authCode{
		ClientID: req.ClientID, RedirectURI: req.RedirectURI, CodeChallenge: req.CodeChallenge,
		GrantID: g.ID, Expires: s.now().Add(codeTTL),
	}
	s.mu.Unlock()
	s.journal.Write(Entry{Event: EventLogin, User: user, Client: req.ClientID})
	http.Redirect(w, r, withQuery(req.RedirectURI, url.Values{"code": {code}, "state": {req.State}}), http.StatusFound)
}

// serveToken exchanges a code (with its PKCE verifier) or a refresh token for
// a work token and a new refresh token; the used refresh token dies.
func (s *AuthServer) serveToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "форма не прочиталась")
		return
	}
	f := r.PostForm
	switch f.Get("grant_type") {
	case "authorization_code":
		s.exchangeCode(w, f)
	case "refresh_token":
		s.exchangeRefresh(w, f)
	default:
		oauthError(w, http.StatusBadRequest, "unsupported_grant_type", "поддерживаются authorization_code и refresh_token")
	}
}

func (s *AuthServer) exchangeCode(w http.ResponseWriter, f url.Values) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := hashToken(f.Get("code"))
	c := s.codes[key]
	delete(s.codes, key) // a code is good for one try, right or wrong
	if c == nil || s.now().After(c.Expires) || c.ClientID != f.Get("client_id") || c.RedirectURI != f.Get("redirect_uri") {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "код не найден, истёк или выдан другому клиенту")
		return
	}
	if !pkceMatches(f.Get("code_verifier"), c.CodeChallenge) {
		delete(s.grants, c.GrantID)
		oauthError(w, http.StatusBadRequest, "invalid_grant", "code_verifier не подходит к code_challenge")
		return
	}
	g := s.grants[c.GrantID]
	if g == nil {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "вход отозван")
		return
	}
	s.issueLocked(w, g)
}

func (s *AuthServer) exchangeRefresh(w http.ResponseWriter, f url.Values) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := hashToken(f.Get("refresh_token"))
	t := s.refresh[key]
	delete(s.refresh, key)
	var g *grant
	if t != nil {
		g = s.grants[t.GrantID]
	}
	if t == nil || g == nil || s.now().After(t.Expires) || g.ClientID != f.Get("client_id") {
		oauthError(w, http.StatusBadRequest, "invalid_grant", "токен продления не найден или истёк, войдите заново")
		return
	}
	if _, ok := s.allow.Lookup(g.User); !ok {
		s.revokeGrantLocked(g.ID)
		oauthError(w, http.StatusBadRequest, "invalid_grant", "пользователя нет в списке допуска шлюза")
		return
	}
	s.journal.Write(Entry{Event: EventTokenRefresh, User: g.User, Client: g.ClientID})
	s.issueLocked(w, g)
}

// issueLocked hands out a work token and a refresh token of grant g. Neither
// outlives the grant.
func (s *AuthServer) issueLocked(w http.ResponseWriter, g *grant) {
	now := s.now()
	accessExp := minTime(now.Add(AccessTokenTTL), g.Expires)
	access, refresh := randomID(), randomID()
	s.access[hashToken(access)] = &token{GrantID: g.ID, Expires: accessExp}
	s.refresh[hashToken(refresh)] = &token{GrantID: g.ID, Expires: g.Expires}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  access,
		"token_type":    "Bearer",
		"expires_in":    int(accessExp.Sub(now).Seconds()),
		"refresh_token": refresh,
	})
}

// serveRevoke gives up a token (RFC 7009): the whole sign-in it belongs to is
// revoked. An unknown token is not an error.
func (s *AuthServer) serveRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		oauthError(w, http.StatusBadRequest, "invalid_request", "форма не прочиталась")
		return
	}
	key := hashToken(r.PostForm.Get("token"))
	s.mu.Lock()
	t := s.access[key]
	if t == nil {
		t = s.refresh[key]
	}
	if t != nil {
		if g := s.grants[t.GrantID]; g != nil {
			s.journal.Write(Entry{Event: EventRevoke, User: g.User, Client: g.ClientID})
		}
		s.revokeGrantLocked(t.GrantID)
	}
	s.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

// Verify is the token verifier of the MCP endpoint: a live work token of a
// user who is still on the allowlist. UserID is the 1C user name.
func (s *AuthServer) Verify(_ context.Context, raw string, _ *http.Request) (*auth.TokenInfo, error) {
	s.mu.Lock()
	t := s.access[hashToken(raw)]
	var g *grant
	if t != nil {
		g = s.grants[t.GrantID]
	}
	s.mu.Unlock()
	if t == nil || g == nil || s.now().After(t.Expires) {
		return nil, auth.ErrInvalidToken
	}
	if _, ok := s.allow.Lookup(g.User); !ok {
		s.mu.Lock()
		s.revokeGrantLocked(g.ID)
		s.mu.Unlock()
		return nil, auth.ErrInvalidToken
	}
	return &auth.TokenInfo{UserID: g.User, Expiration: t.Expires}, nil
}

func (s *AuthServer) revokeGrantLocked(id string) {
	delete(s.grants, id)
	for k, t := range s.access {
		if t.GrantID == id {
			delete(s.access, k)
		}
	}
	for k, t := range s.refresh {
		if t.GrantID == id {
			delete(s.refresh, k)
		}
	}
}

// sweepLocked drops what has expired; it runs on every new sign-in.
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

func (s *AuthServer) dropOldestClientLocked() {
	var oldest *client
	for _, c := range s.clients {
		if oldest == nil || c.Created.Before(oldest.Created) {
			oldest = c
		}
	}
	if oldest != nil {
		delete(s.clients, oldest.ID)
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

// hashToken is the key under which a token is kept: the map never holds a
// usable token, and a lookup by hash does not leak timing about the token.
func hashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return base64.RawURLEncoding.EncodeToString(sum[:])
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

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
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

func oauthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

//go:embed login.html
var loginHTML string

var loginPage = template.Must(template.New("login").Parse(loginHTML))

type pageData struct {
	Request  string
	Client   string
	Username string
	Error    string
	Action   string
}

func (s *AuthServer) page(w http.ResponseWriter, status int, d pageData) {
	d.Action = pathLogin
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'")
	w.WriteHeader(status)
	_ = loginPage.Execute(w, d)
}
