package source

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestHTTPSourceAuthentication pins who authenticates a connector request: the
// authorizer when there is one (the gateway's JWT), else Basic auth with the
// user and password of the base, else nothing.
func TestHTTPSourceAuthentication(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewEncoder(w).Encode(map[string]any{"name": "Конфигурация"})
	}))
	defer srv.Close()

	basic := httptest.NewRequest(http.MethodGet, "/", nil)
	basic.SetBasicAuth("Оператор", "секрет")

	cases := []struct {
		name string
		src  *HTTPSource
		want string
	}{
		{name: "authorizer", src: NewHTTPSourceAuth(srv.URL, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer подписанный-токен")
		}), want: "Bearer подписанный-токен"},
		{name: "basic", src: NewHTTPSource(srv.URL, "Оператор", "секрет"), want: basic.Header.Get("Authorization")},
		{name: "anonymous", src: NewHTTPSource(srv.URL, "", ""), want: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			gotAuth = "unset"
			if _, err := c.src.ConfigurationInfo(context.Background()); err != nil {
				t.Fatalf("ConfigurationInfo: %v", err)
			}
			if gotAuth != c.want {
				t.Errorf("Authorization = %q, want %q", gotAuth, c.want)
			}
		})
	}
}
