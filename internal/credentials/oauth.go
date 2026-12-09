package credentials

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most bytes of an OAuth endpoint's answer read. Real ones are a few hundred
const maxReply = 1 << 20

// Reply is an OAuth endpoint's whole answer.
type Reply struct {
	Status int
	Header http.Header
	Body   []byte
}

// JSON returns the body as a JSON object, an empty object for other JSON shapes, and an error for anything that isn't JSON.
func (r *Reply) JSON() (map[string]any, error) {
	var payload any
	if err := json.Unmarshal(r.Body, &payload); err != nil {
		return nil, err
	}
	object, _ := payload.(map[string]any)
	if object == nil {
		object = map[string]any{}
	}
	return object, nil
}

// Text returns the whole body as text.
func (r *Reply) Text() string {
	return strings.TrimSpace(strings.ToValidUTF8(string(r.Body), "�"))
}

// RetryAfter returns the wait the answer asks for before trying again. false means the answer did not ask to wait.
func (r *Reply) RetryAfter() (time.Duration, bool) {
	return httpx.RetryAfter(r.Header.Get("Retry-After"))
}

// Client returns a client for OAuth endpoints that goes through the proxy and authorities the profile's environment names, each call
// ending within the timeout. It follows redirects with httpx.Redirect, so a token request never takes its body or its credential
// headers to another origin.
func Client(env httpx.Env, timeout time.Duration) *http.Client {
	return httpx.Client(env, timeout)
}

// Compact returns the client Client gives, except that its secure connections offer only the classic key exchanges. It leaves out the
// post-quantum exchange, because some networks refuse its larger first message, and a sign-in such a network stopped then resumes
// without a restart. It follows redirects with httpx.Redirect, like Client.
func Compact(env httpx.Env, timeout time.Duration) *http.Client {
	transport := httpx.Transport(env).Clone()
	settings := &tls.Config{}
	if transport.TLSClientConfig != nil {
		settings = transport.TLSClientConfig.Clone()
	}
	settings.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256, tls.CurveP384}
	transport.TLSClientConfig = settings
	return &http.Client{Timeout: timeout, Transport: transport, CheckRedirect: httpx.Redirect}
}

// Do sends the request and reads its answer whole, refusing one larger than an OAuth endpoint sends. A client without its own redirect
// check follows redirects with httpx.Redirect, so the body of a token request (a client secret, a refresh token, a code) and its
// credential headers stay on the endpoint origin.
func Do(client *http.Client, request *http.Request) (*Reply, error) {
	if request.Header.Get("Accept") == "" {
		request.Header.Set("Accept", "application/json")
	}
	if client.CheckRedirect == nil {
		guarded := *client
		guarded.CheckRedirect = httpx.Redirect
		client = &guarded
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReply+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxReply {
		return nil, fmt.Errorf("The answer from %s was larger than %s, so it was not read.", request.URL.Host, strs.Size(float64(maxReply)))
	}
	return &Reply{Status: response.StatusCode, Header: response.Header, Body: body}, nil
}

// Posts a form, with the headers given
func PostForm(ctx context.Context, client *http.Client, endpoint string, form url.Values, header map[string]string) (*Reply, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	return Do(client, request)
}

// Posts a JSON body, with the headers given
func PostJSON(ctx context.Context, client *http.Client, endpoint string, body any, header map[string]string) (*Reply, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	for name, value := range header {
		request.Header.Set(name, value)
	}
	return Do(client, request)
}

// Gets the address, with the headers given
func Get(ctx context.Context, client *http.Client, address string, header map[string]string) (*Reply, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	for name, value := range header {
		request.Header.Set(name, value)
	}
	return Do(client, request)
}

// Claims returns a JWT's claims without verifying them, and an empty map when the token is not a JWT.
func Claims(token string) map[string]any {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		return map[string]any{}
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return map[string]any{}
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil || claims == nil {
		return map[string]any{}
	}
	return claims
}

// JWTExpiry returns when a JWT expires. Zero means the token is not a JWT or never states an expiry.
func JWTExpiry(token string) time.Time {
	exp, ok := Claims(token)["exp"].(float64)
	if !ok {
		return time.Time{}
	}
	return time.Unix(int64(exp), int64((exp-float64(int64(exp)))*1e9))
}

// Identity returns who a token signs in as, from the standard claims: the email, otherwise the user name. A plugin reads its vendor's own
// claims itself when the vendor puts the email elsewhere. Empty when the token gives neither
func Identity(token string) string {
	claims := Claims(token)
	for _, key := range []string{"email", "preferred_username", "upn"} {
		if value, ok := claims[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// Fingerprint returns a short mark that tells two secrets apart without showing either: the last six hex characters of the secret's
// SHA-256.
func Fingerprint(secret string) string {
	if strings.TrimSpace(secret) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	text := hex.EncodeToString(sum[:])
	return text[len(text)-6:]
}

// PKCE returns a code verifier made of n random bytes and its S256 challenge. The verifier keeps at most 128 characters, the limit RFC 7636
// sets for a code verifier.
func PKCE(n int) (verifier, challenge string) {
	verifier = strs.Token(n)
	if len(verifier) > 128 {
		verifier = verifier[:128]
	}
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// Text returns a JSON field's text, trimmed, and an empty string when the field is not text.
func Text(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

// Sleeps for d unless ctx ends first, ErrCancelled when it does
func Sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(max(d, 0))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return errors.Join(ErrCancelled, ctx.Err())
	case <-timer.C:
		return nil
	}
}
