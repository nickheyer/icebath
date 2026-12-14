package msgraph

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
	"strings"
	"time"
)

// KeysAddress is the Microsoft identity platform OpenID JWKS endpoint.
const KeysAddress = "https://login.microsoftonline.com/common/discovery/v2.0/keys"

// Publisher is the Microsoft Graph change-notification application ID.
const Publisher = "0bf30f3b-4a52-48df-9a82-234910c4a086"

// skew is the allowed clock skew when validating token timestamps.
const skew = 5 * time.Minute

// Keys maps JWKS key IDs to RSA public keys.
type Keys map[string]*rsa.PublicKey

// ParseKeys parses RSA public keys from a Microsoft JWKS JSON payload.
func ParseKeys(data []byte) (Keys, error) {
	var set struct {
		Keys []struct {
			Type string `json:"kty"`
			ID   string `json:"kid"`
			N    string `json:"n"`
			E    string `json:"e"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("invalid Microsoft signing keys: %w", err)
	}
	keys := Keys{}
	for _, key := range set.Keys {
		if key.Type != "RSA" || key.ID == "" {
			continue
		}
		n, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(key.N, "="))
		if err != nil {
			continue
		}
		e, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(key.E, "="))
		if err != nil || len(e) == 0 || len(e) > 4 {
			continue
		}
		exponent := 0
		for _, b := range e {
			exponent = exponent<<8 | int(b)
		}
		modulus := new(big.Int).SetBytes(n)
		if modulus.Sign() <= 0 || modulus.BitLen() < 2048 || exponent < 3 || exponent%2 == 0 {
			continue
		}
		keys[key.ID] = &rsa.PublicKey{N: modulus, E: exponent}
	}
	if len(keys) == 0 {
		return nil, errors.New("no RSA signing keys found in Microsoft JWKS")
	}
	return keys, nil
}

// claims contains the JWT claims verified by CheckToken.
type claims struct {
	Audience  any     `json:"aud"`
	Issuer    string  `json:"iss"`
	Tenant    string  `json:"tid"`
	Version   string  `json:"ver"`
	Party     string  `json:"azp"`
	App       string  `json:"appid"`
	Expires   float64 `json:"exp"`
	NotBefore float64 `json:"nbf"`
}

// audiences returns the token's aud claim values.
func (c claims) audiences() []string {
	switch v := c.Audience.(type) {
	case string:
		return []string{v}
	case []any:
		var out []string
		for _, item := range v {
			if text, ok := item.(string); ok {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// CheckToken verifies a Graph notification JWT signature, lifetime, audience, Microsoft issuer, tenant, and publisher app, returning the
// tenant ID.
func CheckToken(token string, keys Keys, apps, tenants []string, now time.Time) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("validation token is not a valid JWT")
	}
	var header struct {
		Algorithm string `json:"alg"`
		Key       string `json:"kid"`
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(raw, &header) != nil {
		return "", errors.New("validation token header is invalid")
	}
	if header.Algorithm != "RS256" {
		return "", fmt.Errorf("validation token uses algorithm %s, want RS256", header.Algorithm)
	}
	key := keys[header.Key]
	if key == nil {
		return "", errors.New("validation token signed with unknown key")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("validation token signature is invalid")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		return "", errors.New("validation token signature verification failed")
	}
	var c claims
	raw, err = base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return "", errors.New("validation token claims are invalid")
	}
	if math.IsNaN(c.Expires) || math.IsInf(c.Expires, 0) || c.Expires < 0 || c.Expires > 1e12 {
		return "", errors.New("validation token has invalid exp claim")
	}
	if math.IsNaN(c.NotBefore) || math.IsInf(c.NotBefore, 0) || c.NotBefore < 0 || c.NotBefore > 1e12 {
		return "", errors.New("validation token has invalid nbf claim")
	}
	switch {
	case c.Expires == 0 || now.After(time.Unix(int64(c.Expires), 0).Add(skew)):
		return "", errors.New("validation token has expired")
	case c.NotBefore != 0 && now.Add(skew).Before(time.Unix(int64(c.NotBefore), 0)):
		return "", errors.New("validation token is not valid yet")
	}
	if !slices.ContainsFunc(c.audiences(), func(audience string) bool {
		return slices.ContainsFunc(apps, func(app string) bool { return app != "" && strings.EqualFold(app, audience) })
	}) {
		return "", errors.New("validation token audience does not match configured apps")
	}
	tenant := strings.ToLower(strings.TrimSpace(c.Tenant))
	if tenant == "" || (c.Issuer != "https://sts.windows.net/"+tenant+"/" && c.Issuer != "https://login.microsoftonline.com/"+tenant+"/v2.0") {
		return "", errors.New("validation token issuer does not match its tenant")
	}
	if len(tenants) > 0 && !slices.ContainsFunc(tenants, func(t string) bool { return strings.EqualFold(strings.TrimSpace(t), tenant) }) {
		return "", errors.New("validation token tenant is not in the expected list")
	}
	caller := c.Party
	if c.Version == "1.0" {
		caller = c.App
	}
	if !strings.EqualFold(caller, Publisher) {
		return "", errors.New("validation token was not issued for Microsoft Graph change notifications")
	}
	return tenant, nil
}
