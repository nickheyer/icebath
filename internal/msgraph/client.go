package msgraph

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	msgraphconfig "github.com/lotekrelay/icebath/v2/internal/msgraph/config"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Provider is the chat provider key used to reuse Microsoft app sign-in credentials.
const Provider = "microsoft"

// skew refreshes cached access tokens two minutes before expiry.
const skew = 2 * time.Minute

// Request timeout and maximum retry attempts for transient failures.
const (
	requestLimit = 60 * time.Second
	tries        = 4
)

// answerLimit caps JSON response body reads.
const answerLimit = 32 << 20

// Credentials stores the OAuth app registration and endpoints used to access Microsoft Graph.
type Credentials struct {
	Tenant, Client, Secret, Login, Scope, Graph string
	// Credential source description (Microsoft Graph settings or a chat integration).
	From string
}

// Credentials resolves Microsoft Graph settings for cfg, falling back to a configured Microsoft chat app.
func (g *Graph) Credentials(cfg *config.Config) (Credentials, string) {
	own := Credentials{Tenant: strings.TrimSpace(cfg.GetString(msgraphconfig.TenantID)),
		Client: strings.TrimSpace(cfg.GetString(msgraphconfig.ClientID)), Secret: strings.TrimSpace(cfg.GetString(msgraphconfig.ClientSecret)),
		Login: strings.TrimSpace(cfg.GetString(msgraphconfig.Authority)),
		Scope: strings.TrimSpace(cfg.GetString(msgraphconfig.Scope)),
		Graph: strings.TrimRight(strings.TrimSpace(cfg.GetString(msgraphconfig.GraphURL)), "/"),
		From:  "Microsoft Graph settings"}
	if (own.Client == "" || own.Secret == "" || own.Tenant == "" || own.Login == "") && g.chats != nil {
		if shared, title, ok := g.chats.SignIn(cfg, Provider); ok {
			if own.Client == "" && own.Secret == "" {
				own.Client, own.Secret, own.From = shared.Client, shared.Secret, title+" chat app"
			}
			own.Tenant = cmp.Or(own.Tenant, shared.Tenant)
			own.Login = cmp.Or(own.Login, shared.Login)
		}
	}
	own.Login = strings.TrimRight(cmp.Or(own.Login, msgraphconfig.DefaultAuthority), "/")
	var missing []string
	if own.Client == "" {
		missing = append(missing, "app ID")
	}
	if own.Secret == "" {
		missing = append(missing, "client secret")
	}
	if own.Tenant == "" {
		missing = append(missing, "tenant ID")
	}
	if len(missing) == 0 {
		return own, ""
	}
	return own, "Microsoft Graph is missing " + strs.And(missing) + ". Configure them under Microsoft Graph in settings, or set up the Teams " +
		"chat app to share its app registration."
}

// Failure represents an HTTP error response from Microsoft Graph.
type Failure struct {
	Status        int
	Code, Message string
	Method, Path  string
	Wait          time.Duration
}

func (f *Failure) Error() string {
	text := fmt.Sprintf("Microsoft Graph returned %d for %s %s", f.Status, f.Method, f.Path)
	if f.Message != "" {
		text += ": " + strs.Line(f.Message)
	}
	switch f.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		text += ". The app may be missing a permission or require renewed admin consent in the Azure portal."
	}
	return strings.TrimSuffix(text, ".") + "."
}

// Passing reports whether the failure is transient and safe to retry.
func (f *Failure) Passing() bool {
	return f.Status == http.StatusTooManyRequests || f.Status == http.StatusRequestTimeout || f.Status >= 500
}

// StatusOf extracts the HTTP status code from a Failure error, or 0 otherwise.
func StatusOf(err error) int {
	if failure, ok := errors.AsType[*Failure](err); ok {
		return failure.Status
	}
	return 0
}

// token caches an OAuth access token and its expiration timestamp.
type token struct {
	value string
	until time.Time
}

// Health summarizes cached token status and app configuration for diagnostics.
type Health struct {
	Cached  bool
	Expires time.Time
	Tenant  string
	Client  string
	From    string
	Login   string
}

// tokens caches OAuth access tokens keyed by authority, tenant, client ID, and scope.
type tokens struct {
	mu   sync.Mutex
	kept map[string]token
}

func newTokens() *tokens {
	return &tokens{kept: map[string]token{}}
}

// Client executes authenticated requests against Microsoft Graph.
type Client struct {
	creds  Credentials
	tokens *tokens
	http   *http.Client
	// Optional delegated bearer token overriding app-only credentials.
	fixed string
}

// Client builds a Graph Client for cfg, returning an error if required credentials are missing.
func (g *Graph) Client(cfg *config.Config) (*Client, error) {
	creds, missing := g.Credentials(cfg)
	if missing != "" {
		return nil, errors.New(missing)
	}
	client := httpx.Client(cfg.Getenv, requestLimit)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{creds: creds, tokens: g.tokens, http: client}, nil
}

// As returns a shallow copy of Client authenticated with a delegated user token.
func (c *Client) As(token string) *Client {
	copied := *c
	copied.fixed = strings.TrimSpace(token)
	return &copied
}

// Credentials returns the resolved app credentials used by this client.
func (c *Client) Credentials() Credentials {
	return c.creds
}

// key returns the cache key for this client's app token.
func (c *Client) key() string {
	return c.creds.Login + "|" + c.creds.Tenant + "|" + c.creds.Client + "|" + c.creds.Scope
}

// Health returns the current token cache state and credential metadata.
func (c *Client) Health() Health {
	c.tokens.mu.Lock()
	kept, ok := c.tokens.kept[c.key()]
	c.tokens.mu.Unlock()
	return Health{Cached: ok && time.Now().Before(kept.until), Expires: kept.until, Tenant: c.creds.Tenant, Client: c.creds.Client,
		From: c.creds.From, Login: c.creds.Login}
}

// Token returns a valid app-only access token, refreshing when expired or when fresh is true.
func (c *Client) Token(ctx context.Context, fresh bool) (string, error) {
	c.tokens.mu.Lock()
	kept, ok := c.tokens.kept[c.key()]
	c.tokens.mu.Unlock()
	if ok && !fresh && time.Until(kept.until) > skew {
		return kept.value, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {c.creds.Client}, "client_secret": {c.creds.Secret},
		"scope": {c.creds.Scope}}
	address := c.creds.Login + "/" + url.PathEscape(c.creds.Tenant) + "/oauth2/v2.0/token"
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	answer, err := c.http.Do(request)
	if err != nil {
		return "", fmt.Errorf("Could not reach Microsoft authentication server: %s", httpx.Unaddressed(err).Error())
	}
	defer answer.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(answer.Body, 1<<20))
	var granted struct {
		Token       string `json:"access_token"`
		Seconds     int    `json:"expires_in"`
		Description string `json:"error_description"`
		Error       string `json:"error"`
	}
	json.Unmarshal(body, &granted)
	if answer.StatusCode >= 400 || granted.Token == "" {
		return "", fmt.Errorf("Microsoft rejected app authentication with status %d: %s", answer.StatusCode,
			strs.Line(strs.Filled(granted.Description, granted.Error, http.StatusText(answer.StatusCode))))
	}
	got := token{value: granted.Token, until: time.Now().Add(time.Duration(max(granted.Seconds, 60)) * time.Second)}
	c.tokens.mu.Lock()
	c.tokens.kept[c.key()] = got
	c.tokens.mu.Unlock()
	return got.value, nil
}

// forget evicts the cached token for this client.
func (c *Client) forget() {
	c.tokens.mu.Lock()
	delete(c.tokens.kept, c.key())
	c.tokens.mu.Unlock()
}

// address resolves a relative Graph path or returns a full URL unchanged.
func (c *Client) address(path string) string {
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		return path
	}
	return c.creds.Graph + "/" + strings.TrimPrefix(path, "/")
}

// ours reports whether address shares the configured Graph origin so bearer tokens never leak to external hosts or plain HTTP.
func (c *Client) ours(address string) bool {
	return httpx.SameBaseOrigin(c.creds.Graph, address)
}

// do sends an authenticated Graph HTTP request with retry and Retry-After backoff for transient errors.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any, header http.Header) (*http.Response, error) {
	address := c.address(path)
	if len(query) > 0 {
		address += "?" + query.Encode()
	}
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	var last error
	for attempt := range tries {
		request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		for name, values := range header {
			request.Header[name] = values
		}
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		switch {
		case c.fixed != "" && c.ours(address):
			request.Header.Set("Authorization", "Bearer "+c.fixed)
		case c.ours(address):
			value, err := c.Token(ctx, attempt > 0 && StatusOf(last) == http.StatusUnauthorized)
			if err != nil {
				return nil, err
			}
			request.Header.Set("Authorization", "Bearer "+value)
		}
		answer, err := c.http.Do(request)
		wait := httpx.Backoff(attempt, nil)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = fmt.Errorf("Could not reach Microsoft Graph: %s", httpx.Unaddressed(err).Error())
		case answer.StatusCode < 400:
			return answer, nil
		default:
			failure := failed(answer, method, path)
			answer.Body.Close()
			last = failure
			if failure.Status == http.StatusUnauthorized && attempt == 0 && c.fixed == "" {
				c.forget()
				continue
			}
			if !failure.Passing() {
				return nil, failure
			}
			if failure.Wait > 0 {
				wait = min(failure.Wait, 2*time.Minute)
			}
		}
		if attempt == tries-1 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, last
}

// failed parses a Graph HTTP error response into a Failure.
func failed(answer *http.Response, method, path string) *Failure {
	data, _ := io.ReadAll(io.LimitReader(answer.Body, 64<<10))
	var said struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	json.Unmarshal(data, &said)
	failure := &Failure{Status: answer.StatusCode, Code: said.Error.Code, Message: said.Error.Message, Method: method, Path: shownPath(path)}
	if failure.Message == "" {
		failure.Message = strs.Line(strings.ToValidUTF8(string(data), ""))
	}
	if wait, ok := httpx.RetryAfter(answer.Header.Get("Retry-After")); ok {
		failure.Wait = wait
	}
	return failure
}

// shownPath strips query parameters (which may contain SAS tokens) from path for safe error reporting.
func shownPath(path string) string {
	before, _, _ := strings.Cut(path, "?")
	return before
}

// Get sends a GET request and decodes the JSON response into out.
func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	answer, err := c.do(ctx, http.MethodGet, path, query, nil, nil)
	if err != nil {
		return err
	}
	return decode(answer, out)
}

// Send sends a request with an optional JSON body and decodes the response into out.
func (c *Client) Send(ctx context.Context, method, path string, body, out any) error {
	answer, err := c.do(ctx, method, path, nil, body, nil)
	if err != nil {
		return err
	}
	return decode(answer, out)
}

// decode reads and unmarshals a JSON response body into out, ignoring empty bodies.
func decode(answer *http.Response, out any) error {
	defer answer.Body.Close()
	data, err := io.ReadAll(io.LimitReader(answer.Body, answerLimit))
	if err != nil {
		return err
	}
	if out == nil || len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("Microsoft Graph returned non-JSON response from %s.", answer.Request.URL.Path)
	}
	return nil
}

// Collect fetches all pages of a Graph collection by following @odata.nextLink.
func (c *Client) Collect(ctx context.Context, path string, query url.Values) ([]json.RawMessage, error) {
	var out []json.RawMessage
	next := path
	for next != "" {
		var page struct {
			Value []json.RawMessage `json:"value"`
			Next  string            `json:"@odata.nextLink"`
		}
		if err := c.Get(ctx, next, query, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Value...)
		next, query = page.Next, nil
	}
	return out, nil
}

// Download streams path into file atomically via a .part file, returning byte size and Content-Type.
func (c *Client) Download(ctx context.Context, path, file string, accept string) (int64, string, error) {
	header := http.Header{}
	if accept != "" {
		header.Set("Accept", accept)
	}
	answer, err := c.do(ctx, http.MethodGet, path, nil, nil, header)
	if err != nil {
		return 0, "", err
	}
	defer answer.Body.Close()
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return 0, "", err
	}
	part := file + ".part"
	out, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	size, err := io.Copy(out, answer.Body)
	if closed := out.Close(); err == nil {
		err = closed
	}
	if err != nil {
		os.Remove(part)
		return 0, "", fmt.Errorf("Microsoft Graph download failed: %s", err.Error())
	}
	if err := os.Rename(part, file); err != nil {
		os.Remove(part)
		return 0, "", err
	}
	return size, answer.Header.Get("Content-Type"), nil
}
