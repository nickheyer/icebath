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

	"github.com/nickheyer/icebath/v2/internal/config"
	msgraphconfig "github.com/nickheyer/icebath/v2/internal/msgraph/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Provider name a chat app of Microsoft gives its sign-in under, which Graph shares
const Provider = "microsoft"

// A token is fetched again this long before it ends, alpha's 120 seconds
const skew = 2 * time.Minute

// Longest one request takes, and the tries of one that failed for a reason that passes
const (
	requestLimit = 60 * time.Second
	tries        = 4
)

// Most bytes of an answer read as JSON
const answerLimit = 32 << 20

// How the app reaches Microsoft Graph for a profile: its organisation, client id and secret, where it signs in and what its token is asked
// for, Graph's address, and whose they are
type Credentials struct {
	Tenant, Client, Secret, Login, Scope, Graph string
	// The settings of Microsoft Graph, or the chat app whose sign-in they share, by its title
	From string
}

// The app registration of the profile: the settings of Microsoft Graph, each empty one taken from the chat app of the organisation that
// signs in at Microsoft. What is missing, in words a user reads
func (g *Graph) Credentials(cfg *config.Config) (Credentials, string) {
	own := Credentials{Tenant: strings.TrimSpace(cfg.GetString(msgraphconfig.TenantID)),
		Client: strings.TrimSpace(cfg.GetString(msgraphconfig.ClientID)), Secret: strings.TrimSpace(cfg.GetString(msgraphconfig.ClientSecret)),
		Login: strings.TrimSpace(cfg.GetString(msgraphconfig.Authority)),
		Scope: strings.TrimSpace(cfg.GetString(msgraphconfig.Scope)),
		Graph: strings.TrimRight(strings.TrimSpace(cfg.GetString(msgraphconfig.GraphURL)), "/"),
		From:  "the Microsoft Graph settings"}
	if (own.Client == "" || own.Secret == "" || own.Tenant == "" || own.Login == "") && g.chats != nil {
		if shared, title, ok := g.chats.SignIn(cfg, Provider); ok {
			if own.Client == "" && own.Secret == "" {
				own.Client, own.Secret, own.From = shared.Client, shared.Secret, "the "+title+" chat app"
			}
			own.Tenant = cmp.Or(own.Tenant, shared.Tenant)
			own.Login = cmp.Or(own.Login, shared.Login)
		}
	}
	own.Login = strings.TrimRight(cmp.Or(own.Login, msgraphconfig.DefaultAuthority), "/")
	var missing []string
	if own.Client == "" {
		missing = append(missing, "the app id")
	}
	if own.Secret == "" {
		missing = append(missing, "the client secret")
	}
	if own.Tenant == "" {
		missing = append(missing, "the organisation")
	}
	if len(missing) == 0 {
		return own, ""
	}
	return own, "Microsoft Graph lacks " + strs.And(missing) + ". Set them under Microsoft Graph in the settings, or set up the Teams " +
		"chat app, whose app registration is used while these are empty."
}

// A failure Microsoft Graph answered: its status, its code and words, and how long it asked to wait
type Failure struct {
	Status        int
	Code, Message string
	Method, Path  string
	Wait          time.Duration
}

func (f *Failure) Error() string {
	text := fmt.Sprintf("Microsoft Graph answered %d to %s %s", f.Status, f.Method, f.Path)
	if f.Message != "" {
		text += ": " + strs.Line(f.Message)
	}
	switch f.Status {
	case http.StatusUnauthorized, http.StatusForbidden:
		text += ". The app may lack a permission, or an admin may need to grant consent to it again in the Azure portal."
	}
	return strings.TrimSuffix(text, ".") + "."
}

// Whether the failure passes, so the same request may go again later
func (f *Failure) Passing() bool {
	return f.Status == http.StatusTooManyRequests || f.Status == http.StatusRequestTimeout || f.Status >= 500
}

// Status of a failure of Graph, 0 for any other error
func StatusOf(err error) int {
	if failure, ok := errors.AsType[*Failure](err); ok {
		return failure.Status
	}
	return 0
}

// A token of the app and when it ends
type token struct {
	value string
	until time.Time
}

// How the token of an app registration stands, as a user checks it
type Health struct {
	Cached  bool
	Expires time.Time
	Tenant  string
	Client  string
	From    string
	Login   string
}

// Tokens of the app registrations of the profiles, by where they sign in, their organisation and their client
type tokens struct {
	mu   sync.Mutex
	kept map[string]token
}

func newTokens() *tokens {
	return &tokens{kept: map[string]token{}}
}

// A Graph client of an app registration
type Client struct {
	creds  Credentials
	tokens *tokens
	http   *http.Client
	// A user's token the client sends in place of the app's, empty for the app's
	fixed string
}

// The Graph client of the profile's app registration, refused with what is missing
func (g *Graph) Client(cfg *config.Config) (*Client, error) {
	creds, missing := g.Credentials(cfg)
	if missing != "" {
		return nil, errors.New(missing)
	}
	client := httpx.Client(cfg.Getenv, requestLimit)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{creds: creds, tokens: g.tokens, http: client}, nil
}

// The client sending a user's token in place of the app's, such as one that may post in a chat
func (c *Client) As(token string) *Client {
	copied := *c
	copied.fixed = strings.TrimSpace(token)
	return &copied
}

// The app registration the client reaches Graph with
func (c *Client) Credentials() Credentials {
	return c.creds
}

// Key a token is kept under
func (c *Client) key() string {
	return c.creds.Login + "|" + c.creds.Tenant + "|" + c.creds.Client + "|" + c.creds.Scope
}

// How the token of the client stands
func (c *Client) Health() Health {
	c.tokens.mu.Lock()
	kept, ok := c.tokens.kept[c.key()]
	c.tokens.mu.Unlock()
	return Health{Cached: ok && time.Now().Before(kept.until), Expires: kept.until, Tenant: c.creds.Tenant, Client: c.creds.Client,
		From: c.creds.From, Login: c.creds.Login}
}

// A token of the app, the one kept while it lasts unless a fresh one is asked for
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
		return "", fmt.Errorf("Microsoft's sign-in could not be reached: %s", httpx.Unaddressed(err).Error())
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
		return "", fmt.Errorf("Microsoft refused the app's sign-in with %d: %s", answer.StatusCode,
			strs.Line(strs.Filled(granted.Description, granted.Error, http.StatusText(answer.StatusCode))))
	}
	got := token{value: granted.Token, until: time.Now().Add(time.Duration(max(granted.Seconds, 60)) * time.Second)}
	c.tokens.mu.Lock()
	c.tokens.kept[c.key()] = got
	c.tokens.mu.Unlock()
	return got.value, nil
}

// Forgets the kept token of the client
func (c *Client) forget() {
	c.tokens.mu.Lock()
	delete(c.tokens.kept, c.key())
	c.tokens.mu.Unlock()
}

// Address of a path of Graph, or the address itself when it is whole
func (c *Client) address(path string) string {
	if strings.HasPrefix(path, "https://") || strings.HasPrefix(path, "http://") {
		return path
	}
	return c.creds.Graph + "/" + strings.TrimPrefix(path, "/")
}

// Whether an address is one of Graph, which the app's token is sent to: an address on the origin of Graph's address, its scheme, host
// and effective port, so a next page or a download address on plain http or on another port never gets the token. A download address
// Graph hands out on another host carries its own permission
func (c *Client) ours(address string) bool {
	return httpx.SameBaseOrigin(c.creds.Graph, address)
}

// Makes one request with the app's token, trying again after a token refused once, a rate limit or a failure of Graph that passes, as
// long as Retry-After asks or half a second doubling to eight. The answer whose status is below 400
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
			last = fmt.Errorf("Microsoft Graph could not be reached: %s", httpx.Unaddressed(err).Error())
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

// The failure an answer of Graph says, in Graph's own words where it gave some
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

// A path as a failure names it, without the query of a download address, which carries its permission
func shownPath(path string) string {
	before, _, _ := strings.Cut(path, "?")
	return before
}

// Reads the JSON answer of a GET into out
func (c *Client) Get(ctx context.Context, path string, query url.Values, out any) error {
	answer, err := c.do(ctx, http.MethodGet, path, query, nil, nil)
	if err != nil {
		return err
	}
	return decode(answer, out)
}

// Sends the body and reads the JSON answer into out, nil out for none
func (c *Client) Send(ctx context.Context, method, path string, body, out any) error {
	answer, err := c.do(ctx, method, path, nil, body, nil)
	if err != nil {
		return err
	}
	return decode(answer, out)
}

// Decodes a JSON answer into out, an empty answer leaving out as it is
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
		return fmt.Errorf("Microsoft Graph answered %s with a response that is not JSON.", answer.Request.URL.Path)
	}
	return nil
}

// Every item of a collection of Graph, following @odata.nextLink from page to page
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

// Downloads what the path holds into the file, through a part file renamed once it is whole: its size and type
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
		return 0, "", fmt.Errorf("The download from Microsoft Graph broke off: %s", err.Error())
	}
	if err := os.Rename(part, file); err != nil {
		os.Remove(part)
		return 0, "", err
	}
	return size, answer.Header.Get("Content-Type"), nil
}
