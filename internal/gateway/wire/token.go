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
	"strings"
	"sync"
	"time"
)

// How long before a token runs out a new one is asked for, and how far the clocks of two computers may be apart
const (
	early  = time.Minute
	leeway = 5 * time.Minute
)

// How long the keys a service publishes are kept, and how soon after a look they may be looked at again for a key that is not among them
const (
	keysFor   = 12 * time.Hour
	keysAgain = time.Minute
)

// A token of a service that is good for a while: fetched when first asked for, kept until shortly before it runs out, and fetched again
// then. Fetch asks the service for one and says how long it is good for
type Token struct {
	Fetch func(ctx context.Context) (string, time.Duration, error)

	mu    sync.Mutex
	value string
	until time.Time
}

// The token, asked of the service when there is none that is still good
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
		return "", errors.New("the service did not return a token")
	}
	t.value, t.until = value, time.Now().Add(max(life-early, life/2))
	return value, nil
}

// Forgets the token, as after the service refused it, so the next one asked for is new
func (t *Token) Drop() {
	t.mu.Lock()
	t.value = ""
	t.mu.Unlock()
}

// What a signed token says
type Claims map[string]any

// The text a claim holds, empty when it holds none
func (c Claims) Text(name string) string {
	text, _ := c[name].(string)
	return text
}

// Whether the token is meant for one of the audiences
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

// The keys a service signs its tokens with, read from the address it publishes them at and kept for a while
type Keys struct {
	URL    string
	Client *http.Client

	mu     sync.Mutex
	keys   map[string]*rsa.PublicKey
	at     time.Time
	looked time.Time
}

// The key of the id, the published keys read again when it is not among the ones kept, since services change their keys
func (k *Keys) key(ctx context.Context, id string) (*rsa.PublicKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key := k.keys[id]; key != nil && time.Since(k.at) < keysFor {
		return key, nil
	}
	if time.Since(k.looked) < keysAgain && k.keys != nil {
		return nil, fmt.Errorf("the token is signed with a key the service does not publish")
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
		client = http.DefaultClient
	}
	if err := JSON(ctx, client, http.MethodGet, k.URL, nil, nil, &published); err != nil {
		return nil, fmt.Errorf("the service's keys could not be read: %w", err)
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
	return nil, fmt.Errorf("the token is signed with a key the service does not publish")
}

// Checks that the service signed the token and that its time is now, and gives what it says. Who it is from and for is the caller's to
// check, as that differs by service
func (k *Keys) Verify(ctx context.Context, token string) (Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("that is not a signed token")
	}
	var header struct {
		Algorithm string `json:"alg"`
		Key       string `json:"kid"`
	}
	if err := segment(parts[0], &header); err != nil {
		return nil, err
	}
	if header.Algorithm != "RS256" {
		return nil, fmt.Errorf("the token is signed the %s way, which is not taken", header.Algorithm)
	}
	signature, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[2], "="))
	if err != nil {
		return nil, errors.New("the signature of the token can't be read")
	}
	key, err := k.key(ctx, header.Key)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], signature); err != nil {
		return nil, errors.New("the signature of the token is wrong")
	}
	claims := Claims{}
	if err := segment(parts[1], &claims); err != nil {
		return nil, err
	}
	now := time.Now()
	expires, ok := claims["exp"].(float64)
	if !ok || now.After(time.Unix(int64(expires), 0).Add(leeway)) {
		return nil, errors.New("the token ran out")
	}
	if from, ok := claims["nbf"].(float64); ok && now.Before(time.Unix(int64(from), 0).Add(-leeway)) {
		return nil, errors.New("the token is not good yet")
	}
	return claims, nil
}

// Reads one part of a signed token
func segment(encoded string, out any) error {
	data, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(encoded, "="))
	if err != nil {
		return errors.New("the token can't be read")
	}
	if err := json.Unmarshal(data, out); err != nil {
		return errors.New("the token can't be read")
	}
	return nil
}

// A token that says the claims, signed with the key, the id of which is named when given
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

// What a signed token says, read without checking who signed it: good only for telling whose keys to check it with
func Peek(token string) Claims {
	claims := Claims{}
	if parts := strings.Split(token, "."); len(parts) == 3 {
		segment(parts[1], &claims)
	}
	return claims
}
