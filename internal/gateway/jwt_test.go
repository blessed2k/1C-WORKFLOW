package gateway

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blessed2k/1C-WORKFLOW/internal/gateway/gatewaytest"
)

var testKey = []byte("0123456789abcdef0123456789abcdef0123456789ab")

func fixedSigner(t *testing.T, ttl time.Duration, at time.Time) *Signer {
	t.Helper()
	s, err := NewSigner(testKey, DefaultIssuer, DefaultAudience, ttl)
	if err != nil {
		t.Fatalf("NewSigner: %v", err)
	}
	s.now = func() time.Time { return at }
	return s
}

func TestSignerToken(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	s := fixedSigner(t, 5*time.Minute, at)
	token := s.Token("Иванова Мария")

	cases := []struct {
		name    string
		key     []byte
		aud     string
		now     time.Time
		wantErr bool
	}{
		{name: "valid now", key: testKey, aud: DefaultAudience, now: at},
		{name: "valid within clock skew before iat", key: testKey, aud: DefaultAudience, now: at.Add(-clockSkew + time.Second)},
		{name: "expired after ttl", key: testKey, aud: DefaultAudience, now: at.Add(5 * time.Minute), wantErr: true},
		{name: "foreign key", key: []byte("another-key-another-key-another-key!!"), aud: DefaultAudience, now: at, wantErr: true},
		{name: "foreign audience", key: testKey, aud: "other", now: at, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			claims, err := gatewaytest.Verify(token, c.key, DefaultIssuer, c.aud, c.now)
			if c.wantErr {
				if err == nil {
					t.Fatalf("Verify accepted the token: %v", claims)
				}
				return
			}
			if err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if claims["sub"] != "Иванова Мария" {
				t.Errorf("sub = %v", claims["sub"])
			}
			if claims["iat"] != float64(at.Unix()) || claims["exp"] != float64(at.Add(5*time.Minute).Unix()) {
				t.Errorf("iat/exp = %v/%v", claims["iat"], claims["exp"])
			}
			if jti, _ := claims["jti"].(string); len(jti) != 32 {
				t.Errorf("jti = %q, want 32 hex digits", jti)
			}
		})
	}

	if again := s.Token("Иванова Мария"); again == token {
		t.Error("two tokens of one moment are equal: jti does not vary")
	}
}

func TestSignerAuthorizeSetsBearer(t *testing.T) {
	at := time.Now()
	s := fixedSigner(t, time.Minute, at)
	req, _ := http.NewRequest(http.MethodGet, "http://base/hs/mcp-1c/configuration", nil)
	s.Authorize("Петров Олег")(req)
	token, ok := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	if !ok {
		t.Fatalf("Authorization = %q", req.Header.Get("Authorization"))
	}
	claims, err := gatewaytest.Verify(token, testKey, DefaultIssuer, DefaultAudience, at)
	if err != nil || claims["sub"] != "Петров Олег" {
		t.Fatalf("claims %v, err %v", claims, err)
	}
}

func TestNewSignerRefuses(t *testing.T) {
	cases := []struct {
		name     string
		key      []byte
		iss, aud string
		ttl      time.Duration
	}{
		{name: "short key", key: []byte("short"), iss: "i", aud: "a", ttl: time.Minute},
		{name: "no issuer", key: testKey, iss: " ", aud: "a", ttl: time.Minute},
		{name: "no audience", key: testKey, iss: "i", aud: "", ttl: time.Minute},
		{name: "zero ttl", key: testKey, iss: "i", aud: "a", ttl: 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := NewSigner(c.key, c.iss, c.aud, c.ttl); err == nil {
				t.Fatal("NewSigner accepted it")
			}
		})
	}
}

func TestLoadKeyFile(t *testing.T) {
	key := "q8Vn3J0mW8Hk2vB7xY1pL4sT6uE9rA5cD0fG2hJ4kL8="
	cases := []struct {
		name    string
		content []byte
		want    string
		wantErr bool
	}{
		{name: "plain line", content: []byte(key), want: key},
		{name: "BOM and CRLF", content: append([]byte{0xEF, 0xBB, 0xBF}, []byte(key+"\r\n")...), want: key},
		{name: "empty", content: []byte("  \r\n"), wantErr: true},
		{name: "too short", content: []byte("abc"), wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jwt.key")
			if err := os.WriteFile(path, c.content, 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := LoadKeyFile(path)
			if c.wantErr {
				if err == nil {
					t.Fatalf("LoadKeyFile accepted %q", c.content)
				}
				return
			}
			if err != nil || string(got) != c.want {
				t.Fatalf("LoadKeyFile = %q, %v", got, err)
			}
		})
	}
	if _, err := LoadKeyFile(filepath.Join(t.TempDir(), "missing.key")); err == nil {
		t.Error("LoadKeyFile of a missing file did not fail")
	}
}
