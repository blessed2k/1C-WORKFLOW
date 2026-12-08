package gatewaytest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Tokens are what the token endpoint of the gateway handed out.
type Tokens struct {
	ClientID  string
	Access    string
	Refresh   string
	ExpiresIn int
}

// HTTPError is an answer of the gateway the flow did not expect.
type HTTPError struct {
	Step   string
	Status int
	Body   string
}

func (e *HTTPError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %.300s", e.Step, e.Status, e.Body)
}

// RedirectURI is the return address of the test client; nothing listens there:
// the flow reads the code from the redirect itself.
const RedirectURI = "http://127.0.0.1:9/callback"

var (
	requestField = regexp.MustCompile(`name="request" value="([^"]+)"`)
	formAction   = regexp.MustCompile(`<form method="post" action="([^"]+)"`)
)

// noRedirects keeps the redirects of the flow for the flow to read.
var noRedirects = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// Login signs user in at the gateway at issuer as a native MCP client does:
// metadata, client registration, the sign-in page, the form, the code exchange
// with the PKCE verifier.
func Login(ctx context.Context, issuer, user, password string) (Tokens, error) {
	meta, err := metadata(ctx, issuer)
	if err != nil {
		return Tokens{}, err
	}
	clientID, err := register(ctx, meta["registration_endpoint"])
	if err != nil {
		return Tokens{}, err
	}
	verifier := randomString()
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {clientID}, "redirect_uri": {RedirectURI},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"state": {"gatewaytest-state"},
	}
	status, page, _, err := do(ctx, http.MethodGet, meta["authorization_endpoint"]+"?"+q.Encode(), nil, "")
	if err != nil {
		return Tokens{}, err
	}
	reqID, action := requestField.FindStringSubmatch(page), formAction.FindStringSubmatch(page)
	if status != http.StatusOK || reqID == nil || action == nil {
		return Tokens{}, &HTTPError{Step: "authorize", Status: status, Body: page}
	}
	loginURL, err := url.Parse(issuer)
	if err != nil {
		return Tokens{}, err
	}
	loginURL = loginURL.ResolveReference(&url.URL{Path: action[1]})
	form := url.Values{"request": {reqID[1]}, "username": {user}, "password": {password}}
	status, page, location, err := do(ctx, http.MethodPost, loginURL.String(), strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return Tokens{}, err
	}
	back, perr := url.Parse(location)
	if status != http.StatusFound || perr != nil || back.Query().Get("code") == "" {
		return Tokens{}, &HTTPError{Step: "login", Status: status, Body: page}
	}
	if back.Query().Get("state") != "gatewaytest-state" {
		return Tokens{}, &HTTPError{Step: "login", Status: status, Body: "state lost: " + location}
	}
	t, err := Token(ctx, meta["token_endpoint"], url.Values{
		"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "redirect_uri": {RedirectURI},
		"client_id": {clientID}, "code_verifier": {verifier},
	})
	t.ClientID = clientID
	return t, err
}

// Token posts form to the token endpoint.
func Token(ctx context.Context, endpoint string, form url.Values) (Tokens, error) {
	status, body, _, err := do(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return Tokens{}, err
	}
	if status != http.StatusOK {
		return Tokens{}, &HTTPError{Step: "token", Status: status, Body: body}
	}
	var out struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ExpiresIn int    `json:"expires_in"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		return Tokens{}, fmt.Errorf("token answer: %w", err)
	}
	return Tokens{ClientID: form.Get("client_id"), Access: out.Access, Refresh: out.Refresh, ExpiresIn: out.ExpiresIn}, nil
}

func metadata(ctx context.Context, issuer string) (map[string]string, error) {
	status, body, _, err := do(ctx, http.MethodGet, strings.TrimRight(issuer, "/")+"/.well-known/oauth-authorization-server", nil, "")
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &HTTPError{Step: "metadata", Status: status, Body: body}
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(body), &raw); err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range raw {
		if s, ok := v.(string); ok {
			out[k] = s
		}
	}
	return out, nil
}

func register(ctx context.Context, endpoint string) (string, error) {
	status, body, _, err := do(ctx, http.MethodPost, endpoint,
		strings.NewReader(`{"redirect_uris":["`+RedirectURI+`"],"client_name":"gatewaytest","token_endpoint_auth_method":"none"}`), "application/json")
	if err != nil {
		return "", err
	}
	var out struct {
		ClientID string `json:"client_id"`
	}
	if status != http.StatusCreated || json.Unmarshal([]byte(body), &out) != nil || out.ClientID == "" {
		return "", &HTTPError{Step: "register", Status: status, Body: body}
	}
	return out.ClientID, nil
}

func do(ctx context.Context, method, target string, body io.Reader, contentType string) (int, string, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, "", "", err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := noRedirects.Do(req)
	if err != nil {
		return 0, "", "", err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(data), resp.Header.Get("Location"), err
}

func randomString() string {
	var b [48]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}
