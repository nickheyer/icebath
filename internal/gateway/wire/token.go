package wire

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// early refreshes tokens before expiry; leeway allows clock skew during validation.
const (
	early  = time.Minute
	leeway = 5 * time.Minute
)

// keysFor caches fetched JWKS keys; keysAgain rate-limits refreshes on an unknown kid.
const (
	keysFor   = 12 * time.Hour
	keysAgain = time.Minute
)

// Token caches a short-lived bearer token and refreshes it via Fetch before expiration.
type Token struct {
	Fetch func(ctx context.Context) (string, time.Duration, error)

	mu    sync.Mutex
	value string
	until time.Time
}

// Get returns a valid cached token or fetches a new one.
func (t *Token) Get(ctx context.Context) (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.value != "" && time.Now().Before(t.until) {
		return t.value, nil
	}
	value, life, err := t.Fetch(ctx)
	if err != nil {
		return "", err
	}
	if value == "" {
		return "", errors.New("service returned an empty token")
	}
	t.value, t.until = value, time.Now().Add(max(life-early, life/2))
	return value, nil
}

// Drop clears the cached token so the next Get forces a refresh.
func (t *Token) Drop() {
	t.mu.Lock()
	t.value = ""
	t.mu.Unlock()
}

// Claims holds decoded JWT payload claims.
type Claims map[string]any

// Text returns the string value of claim name, or "" if absent or non-string.
func (c Claims) Text(name string) string {
	text, _ := c[name].(string)
	return text
}

// For reports whether the token's aud claim matches any of audiences.
func (c Claims) For(audiences ...string) bool {
	var named []string
	switch audience := c["aud"].(type) {
	case string:
		named = []string{audience}
	case []any:
		for _, one := range audience {
			if text, ok := one.(string); ok {
				named = append(named, text)
			}
		}
	}
	for _, have := range named {
		for _, want := range audiences {
			if have == want {
				return true
			}
		}
	}
	return false
}

// Keys caches RS256 public keys fetched from a JWKS URL for JWT verification.
type Keys struct {
	URL string
	// Client fetches the keys. Nil fetches them with an icebath client that reads its proxy and CA settings from the process environment.
	Client *http.Client

	mu     sync.Mutex
	keys   map[string]*rsa.PublicKey
	at     time.Time
	looked time.Time
}

// key returns the RSA public key for id, refreshing the JWKS cache if needed.
func (k *Keys) key(ctx context.Context, id string) (*rsa.PublicKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key := k.keys[id]; key != nil && time.Since(k.at) < keysFor {
		return key, nil
	}
	if time.Since(k.looked) < keysAgain && k.keys != nil {
		return nil, fmt.Errorf("token signed with unknown key")
	}
	k.looked = time.Now()
	var published struct {
		Keys []struct {
			ID string `json:"kid"`
			N  string `json:"n"`
			E  string `json:"e"`
		} `json:"keys"`
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client := k.Client
	if client == nil {
		// An icebath client, never the default one of the program icebath runs in.
		client = httpx.Client(os.Getenv, 0)
	}
	if err := JSON(ctx, client, http.MethodGet, k.URL, nil, nil, &published); err != nil {
		return nil, fmt.Errorf("failed to fetch signing keys: %w", err)
	}
	keys := map[string]*rsa.PublicKey{}
	for _, one := range published.Keys {
		modulus, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(one.N, "="))
		exponent, failed := base64.RawURLEncoding.DecodeString(strings.TrimRight(one.E, "="))
		if err != nil || failed != nil || len(modulus) == 0 || len(exponent) == 0 || len(exponent) > 4 {
			continue
		}
		e := 0
		for _, b := range exponent {
			e = e<<8 | int(b)
		}
		keys[one.ID] = &rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: e}
	}
	k.keys, k.at = keys, time.Now()
	if key := keys[id]; key != nil {
		return key, nil
	}
	return nil, fmt.Errorf("token signed with unknown key")
}

// Verify validates an RS256 JWT signature and exp/nbf timestamps, returning its claims.
// Callers must validate iss and aud as appropriate for the service.
func (k *Keys) Verify(ctx context.Context, token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("invalid JWT format")
	}
	var header struct {
		Algorithm string `json:"alg"`
		Key       string `json:"kid"`
	}
	if err := segment(parts[0], &header); err != nil {
		return nil, err
	}
	if header.Algorithm != "RS256" {
		return nil, fmt.Errorf("unsupported JWT algorithm %s", header.Algorithm)
	}
	signature, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err != nil {
		return nil, errors.New("invalid JWT signature encoding")
	}
	key, err := k.key(ctx, header.Key)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature); err != nil {
		return nil, errors.New("invalid JWT signature")
	}
	claims := Claims{}
	if err := segment(parts[1], &claims); err != nil {
		return nil, err
	}
	now := time.Now()
	expires, ok := claims["exp"].(float64)
	if !ok || now.After(time.Unix(int64(expires), 0).Add(leeway)) {
		return nil, errors.New("token expired")
	}
	if from, ok := claims["nbf"].(float64); ok && now.Before(time.Unix(int64(from), 0).Add(-leeway)) {
		return nil, errors.New("token not yet valid")
	}
	return claims, nil
}

// segment base64url-decodes and JSON-unmarshals one JWT segment into out.
func segment(encoded string, out any) error {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return errors.New("invalid JWT segment")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("invalid JWT segment")
	}
	return nil
}

// Sign creates an RS256-signed JWT for claims using key and optional key ID id.
func Sign(claims Claims, key *rsa.PrivateKey, id string) (string, error) {
	header := map[string]string{"alg": "RS256", "typ": "JWT"}
	if id != "" {
		header["kid"] = id
	}
	head, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signed := base64.RawURLEncoding.EncodeToString(head) + "." + base64.RawURLEncoding.EncodeToString(body)
	digest := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signed + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// Peek decodes JWT claims without verifying the signature.
func Peek(token string) Claims {
	claims := Claims{}
	if parts := strings.Split(token, "."); len(parts) == 3 {
		segment(parts[1], &claims)
	}
	return claims
}
