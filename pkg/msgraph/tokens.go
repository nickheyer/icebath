package msgraph

import (
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"time"
)

// Where Microsoft publishes the keys its identity platform signs tokens with, which turn over daily
const KeysAddress = "https://login.microsoftonline.com/common/discovery/v2.0/keys"

// The app of Microsoft Graph's change notifications, which every validation token names as the one that asked for it
const Publisher = "0bf30f3b-4a52-48df-9a82-234910c4a086"

// How far the clocks of this computer and Microsoft may differ when a token's times are checked
const skew = 5 * time.Minute

// Signing keys of Microsoft's identity platform, by their key id
type Keys map[string]*rsa.PublicKey

// The RSA keys of a JSON Web Key Set, as Microsoft publishes them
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
		return nil, fmt.Errorf("the signing keys of Microsoft do not read: %w", err)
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
		keys[key.ID] = &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: exponent}
	}
	if len(keys) == 0 {
		return nil, errors.New("Microsoft published no RSA signing key")
	}
	return keys, nil
}

// Claims of a validation token that its check reads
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

// The audiences a token names, one or a list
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

// Checks a validation token of a batch of rich notifications as Graph asks: signed with RS256 by a key of Microsoft's, within its time, for
// one of the apps, issued by Microsoft for its tenant (one of the tenants when any is named), and asked for by Graph's change
// notifications. The tenant it was issued for, or what is wrong with it
func CheckToken(token string, keys Keys, apps, tenants []string, now time.Time) (string, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("the validation token is not a JSON web token")
	}
	var header struct {
		Algorithm string `json:"alg"`
		Key       string `json:"kid"`
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil || json.Unmarshal(raw, &header) != nil {
		return "", errors.New("the header of the validation token does not read")
	}
	if header.Algorithm != "RS256" {
		return "", fmt.Errorf("the validation token is signed with %s, not RS256", header.Algorithm)
	}
	key := keys[header.Key]
	if key == nil {
		return "", errors.New("the validation token is signed with a key Microsoft does not publish")
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("the signature of the validation token does not read")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature) != nil {
		return "", errors.New("the signature of the validation token does not match Microsoft's key")
	}
	var c claims
	raw, err = base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(raw, &c) != nil {
		return "", errors.New("the claims of the validation token do not read")
	}
	switch {
	case c.Expires == 0 || now.After(time.Unix(int64(c.Expires), 0).Add(skew)):
		return "", errors.New("the validation token has expired")
	case c.NotBefore != 0 && now.Add(skew).Before(time.Unix(int64(c.NotBefore), 0)):
		return "", errors.New("the validation token is not valid yet")
	}
	if !slices.ContainsFunc(c.audiences(), func(audience string) bool {
		return slices.ContainsFunc(apps, func(app string) bool { return app != "" && strings.EqualFold(app, audience) })
	}) {
		return "", errors.New("the validation token was issued for another app")
	}
	tenant := strings.ToLower(strings.TrimSpace(c.Tenant))
	if tenant == "" || (c.Issuer != "https://sts.windows.net/"+tenant+"/" && c.Issuer != "https://login.microsoftonline.com/"+tenant+"/v2.0") {
		return "", errors.New("the validation token was not issued by Microsoft for its tenant")
	}
	if len(tenants) > 0 && !slices.ContainsFunc(tenants, func(t string) bool { return strings.EqualFold(strings.TrimSpace(t), tenant) }) {
		return "", errors.New("the validation token was issued for a tenant no notification of the batch names")
	}
	caller := c.Party
	if c.Version == "1.0" {
		caller = c.App
	}
	if !strings.EqualFold(caller, Publisher) {
		return "", errors.New("the validation token was not asked for by Microsoft Graph's change notifications")
	}
	return tenant, nil
}
