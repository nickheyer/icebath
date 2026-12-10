package remote

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// OAuth2 client-credentials environment variable names for Remote Config authentication.
const (
	TokenURLEnv     = "GATEWAY_RELAY_IDP_TOKEN_URL"
	ClientIDEnv     = "GATEWAY_RELAY_IDP_CLIENT_ID"
	ClientSecretEnv = "GATEWAY_RELAY_IDP_CLIENT_SECRET"
	ScopeEnv        = "GATEWAY_RELAY_IDP_SCOPE"
)

// CredentialEnv lists Remote Config connection and OAuth2 credential variables excluded from external secret stores.
var CredentialEnv = []string{URLEnv, InstanceEnv, TokenURLEnv, ClientIDEnv, ClientSecretEnv, ScopeEnv}

// CredentialError reports missing, invalid, or rejected Remote Config authentication credentials.
type CredentialError struct {
	Message   string
	Retryable bool
}

func (e *CredentialError) Error() string { return e.Message }

// grant caches an OAuth2 access token until shortly before expiration.
type grant struct {
	expires time.Time
	token   string
}

// bearer validates the server URL and returns an OAuth2 bearer token.
func (b *Backend) bearer(ctx context.Context, env Env) (string, error) {
	if _, err := planeURL(env); err != nil {
		return "", err
	}
	return b.token(ctx, env)
}

// token returns a cached or freshly fetched OAuth2 client-credentials access token.
func (b *Backend) token(ctx context.Context, env Env) (string, error) {
	tokenURL, clientID := strings.TrimSpace(env(TokenURLEnv)), strings.TrimSpace(env(ClientIDEnv))
	clientSecret, scope := strings.TrimSpace(env(ClientSecretEnv)), strings.TrimSpace(env(ScopeEnv))
	if tokenURL == "" {
		return "", &CredentialError{Message: "Remote settings require authentication. Set " + TokenURLEnv + ", " + ClientIDEnv + ", and " +
			ClientSecretEnv + " in the keys file for OAuth2 client credentials."}
	}
	if clientID == "" || clientSecret == "" {
		return "", &CredentialError{Message: TokenURLEnv + " is set, but " + ClientIDEnv + " and " + ClientSecretEnv +
			" are not both set. Set both in the keys file."}
	}
	if _, err := checkedURL(tokenURL, TokenURLEnv); err != nil {
		return "", err
	}
	digest := sha256.Sum256([]byte(clientSecret))
	key := strings.Join([]string{tokenURL, clientID, scope, hex.EncodeToString(digest[:])}, "\x00")
	now := time.Now()
	b.mu.Lock()
	cached, ok := b.grants[key]
	b.mu.Unlock()
	if ok && cached.expires.After(now) {
		return cached.token, nil
	}
	form := "grant_type=client_credentials&client_id=" + url.QueryEscape(clientID) + "&client_secret=" + url.QueryEscape(clientSecret)
	if scope != "" {
		form += "&scope=" + url.QueryEscape(scope)
	}
	payload, err := postGrant(ctx, env, tokenURL, form)
	if err != nil {
		if _, refused := errors.AsType[*DestinationError](err); refused {
			return "", err
		}
		return "", &CredentialError{Message: fmt.Sprintf("Authentication at %s failed: %v.", DisplayURL(tokenURL), err), Retryable: true}
	}
	accessToken, _ := payload["access_token"].(string)
	if accessToken == "" {
		return "", &CredentialError{Message: "The token server returned no access_token.", Retryable: true}
	}
	ttl := 60.0
	switch seconds := payload["expires_in"].(type) {
	case int:
		if seconds > 0 {
			ttl = float64(seconds)
		}
	case float64:
		if seconds > 0 {
			ttl = seconds
		}
	}
	wait := time.Duration(math.MaxInt64)
	if ns := max(ttl-30, 0) * float64(time.Second); ns < float64(math.MaxInt64) {
		wait = time.Duration(ns)
	}
	b.mu.Lock()
	b.grants[key] = grant{expires: now.Add(wait), token: accessToken}
	b.mu.Unlock()
	return accessToken, nil
}

// postGrant posts a form-encoded token request and decodes the JSON object response.
func postGrant(ctx context.Context, env Env, tokenURL, body string) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := send(req, env, requestTimeout)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("HTTP %d %s", resp.StatusCode, strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)+" "))
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 && (!utf8.Valid(raw) || !json.Valid(raw)) {
		return nil, errors.New("response is not valid JSON")
	}
	return decodeBody(raw), nil
}
