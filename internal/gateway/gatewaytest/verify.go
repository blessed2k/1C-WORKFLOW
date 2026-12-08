// Package gatewaytest checks tokens of the gateway the way a 1C publication
// does, for tests that play the publication.
package gatewaytest

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Verify checks an HS256 token signed with key for issuer and audience at the
// moment now, and returns its claims. Numbers come back as float64, as
// encoding/json decodes them.
func Verify(token string, key []byte, issuer, audience string, now time.Time) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("token is not three segments")
	}
	var header map[string]any
	if err := decodeSegment(parts[0], &header); err != nil {
		return nil, fmt.Errorf("header: %w", err)
	}
	if header["alg"] != "HS256" {
		return nil, fmt.Errorf("alg = %v, want HS256", header["alg"])
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, errors.New("bad signature")
	}
	var claims map[string]any
	if err := decodeSegment(parts[1], &claims); err != nil {
		return nil, fmt.Errorf("claims: %w", err)
	}
	if claims["iss"] != issuer || claims["aud"] != audience {
		return nil, fmt.Errorf("iss/aud = %v/%v, want %s/%s", claims["iss"], claims["aud"], issuer, audience)
	}
	exp, _ := claims["exp"].(float64)
	nbf, _ := claims["nbf"].(float64)
	if t := float64(now.Unix()); t >= exp || t < nbf {
		return nil, fmt.Errorf("token not valid at %d: nbf %v, exp %v", now.Unix(), nbf, exp)
	}
	return claims, nil
}

func decodeSegment(seg string, out any) error {
	data, err := base64.RawURLEncoding.DecodeString(seg)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}
