// Package gateway holds what the HTTP mode of mcp1c (mcp1c gateway) needs
// besides the MCP transport: the short JWT that lets a 1C publication take the
// gateway's word for who the user is.
//
// The 1C side is a publication of the connector with accessTokenAuthentication
// in default.vrd. 1C checks the signature, the issuer, the audience and the
// expiry of the token and runs the call as the infobase user named in sub, with
// that user's rights. The user needs "Аутентификация токеном доступа" switched
// on; without it 1C answers 500 "Идентификация пользователя в информационной
// базе не выполнена".
package gateway

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// MinKeyBytes is the shortest signing key accepted: HS256 wants at least as many
// bytes as the hash it produces.
const MinKeyBytes = 32

// DefaultIssuer and DefaultAudience are what the gateway signs unless told
// otherwise: the issuer name and accessTokenRecepientName of default.vrd must
// be the same.
const (
	DefaultIssuer   = "mcp-gateway"
	DefaultAudience = "mcp-1c"
)

// DefaultJWTLifetime is how long a token for 1C lives unless told otherwise:
// minutes, since a fresh one is signed for every call anyway.
const DefaultJWTLifetime = 5 * time.Minute

// clockSkew backdates nbf, so that a 1C server whose clock runs a little behind
// the gateway does not refuse a token that is not valid "yet".
const clockSkew = 60 * time.Second

// Signer issues HS256 tokens for a 1C publication. 1C supports only HS256 and
// takes as the key the UTF-8 bytes of the keyInformation string of default.vrd,
// so the key file holds that very string and its bytes are the HMAC key as is.
type Signer struct {
	key      []byte
	issuer   string
	audience string
	ttl      time.Duration
	now      func() time.Time
}

// NewSigner returns a signer for the issuer and audience written in default.vrd
// (issuer name and accessTokenRecepientName). A token lives for ttl.
func NewSigner(key []byte, issuer, audience string, ttl time.Duration) (*Signer, error) {
	if len(key) < MinKeyBytes {
		return nil, fmt.Errorf("ключ подписи короче %d байт", MinKeyBytes)
	}
	if strings.TrimSpace(issuer) == "" || strings.TrimSpace(audience) == "" {
		return nil, errors.New("не заданы издатель и получатель токена (issuer, audience)")
	}
	if ttl <= 0 {
		return nil, errors.New("срок жизни токена должен быть больше нуля")
	}
	return &Signer{key: append([]byte(nil), key...), issuer: issuer, audience: audience, ttl: ttl, now: time.Now}, nil
}

// LoadKeyFile reads the signing key: the keyInformation string of default.vrd,
// one line. A UTF-8 BOM and surrounding white space are dropped (Notepad and
// PowerShell 5.1 add them); the file must not be empty or shorter than
// MinKeyBytes.
func LoadKeyFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("ключ подписи JWT: %w", err)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	key := bytes.TrimSpace(data)
	if len(key) < MinKeyBytes {
		return nil, fmt.Errorf("ключ подписи JWT в %s короче %d байт", path, MinKeyBytes)
	}
	return key, nil
}

// Token signs a token for the 1C user named user (the infobase user name, as
// default.vrd matches sub against the name property).
func (s *Signer) Token(user string) string {
	now := s.now()
	claims := map[string]any{
		"iss": s.issuer,
		"aud": s.audience,
		"sub": user,
		"iat": now.Unix(),
		"nbf": now.Add(-clockSkew).Unix(),
		"exp": now.Add(s.ttl).Unix(),
		"jti": newJTI(),
	}
	header := encodeSegment(map[string]string{"alg": "HS256", "typ": "JWT"})
	signingInput := header + "." + encodeSegment(claims)
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Authorize returns the authenticator of a connector client acting for user:
// every request gets a freshly signed token, so a long session never runs into
// an expired one.
func (s *Signer) Authorize(user string) func(*http.Request) {
	return func(req *http.Request) {
		req.Header.Set("Authorization", "Bearer "+s.Token(user))
	}
}

// encodeSegment is one base64url segment of a JWT. The values are maps of
// strings and integers: marshalling them cannot fail.
func encodeSegment(v any) string {
	data, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(data)
}

// newJTI is a random token id; crypto/rand does not fail on supported systems.
func newJTI() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
