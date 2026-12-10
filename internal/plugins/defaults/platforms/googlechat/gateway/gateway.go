package gateway

import (
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	chatconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/googlechat/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit stays under Google Chat's 4,096-character limit; longer replies are split by the gateway.
const messageLimit = 4000

// API request and Pub/Sub pull timeouts.
const (
	callLimit = 60 * time.Second
	pullLimit = 2 * time.Minute
)

// Maximum HTTP webhook payload size and Pub/Sub pull batch size.
const (
	maxPost   = 4 << 20
	pullBatch = 20
)

// OAuth scopes for the service account and per-user file uploads.
const (
	botScopes = "https://www.googleapis.com/auth/chat.bot https://www.googleapis.com/auth/pubsub"
	userScope = "https://www.googleapis.com/auth/chat.messages.create"
)

const hint = "You are in Google Chat. Bold, italic, strikethrough, inline code, code blocks, and links are supported. Headings render as bold lines " +
	"and tables render as plain text blocks. Keep replies concise. To send a local file, put MEDIA:/absolute/path on its own line " +
	"(requires the user to authorize uploads via /setup-files); public image URLs work without authorization."

// Google Chat markdown dialect using <url|text> links.
var dialect = func() markup.Dialect {
	d := markup.Stars
	d.Link = func(text, address string) string {
		if text == "" || text == address {
			return address
		}
		return "<" + address + "|" + text + ">"
	}
	return d
}()

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    chatconfig.Name,
		Title:   "Google Chat",
		About:   "Your Chat app in Google Workspace",
		Limit:   messageLimit,
		Render:  func(markdown string) string { return markup.Render(markdown, dialect) },
		Buttons: true,
		Hint:    hint,
		Access:  chatconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			heard := strings.TrimSpace(cfg.GetString(chatconfig.Subscription)) != "" || strings.TrimSpace(cfg.GetString(chatconfig.EventsAudience)) != ""
			return heard && strings.TrimSpace(cfg.GetString(chatconfig.ServiceAccount)) != ""
		},
		Connect: connect,
	})
}

// Google Cloud service account JSON key fields.
type serviceAccount struct {
	Email    string `json:"client_email"`
	Key      string `json:"private_key"`
	KeyID    string `json:"private_key_id"`
	TokenURI string `json:"token_uri"`
	Project  string `json:"project_id"`
}

// app manages a Google Chat connection.
type app struct {
	link                        *gateway.Link
	account                     serviceAccount
	key                         *rsa.PrivateKey
	api, pubsub, keysBase       string
	subscription, audience      string
	signer, function            string
	clientID, clientSecret      string
	authURL, tokenURL, tokenURI string
	client                      *http.Client
	// Service account access token.
	token *wire.Token
	// Public key caches keyed by JWKS path.
	keys map[string]*wire.Keys
	// Local HTTP listener address for push webhooks.
	address string

	mu sync.Mutex
	// Last sender email per space, tried first when uploading files.
	senders map[string]string
	// Per-user OAuth tokens keyed by email address.
	users map[string]*wire.Token
	// Active PKCE OAuth flows keyed by user email.
	pending map[string]signIn
	stop    context.CancelFunc
	done    chan struct{}
	// Active placeholder message names and status text keyed by space and thread.
	typing map[string]string
	status map[string]string
}

// connect authenticates the service account and starts Pub/Sub pulling and HTTP event handling.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	a := &app{link: link, api: strings.TrimRight(cfg.GetString(chatconfig.APIURL), "/"),
		pubsub:   strings.TrimRight(cfg.GetString(chatconfig.PubSubURL), "/"),
		keysBase: strings.TrimRight(cfg.GetString(chatconfig.KeysURL), "/"),
		audience: strings.TrimSpace(cfg.GetString(chatconfig.EventsAudience)),
		signer:   strings.TrimSpace(cfg.GetString(chatconfig.EventsSigner)),
		clientID: strings.TrimSpace(cfg.GetString(chatconfig.ClientID)), clientSecret: strings.TrimSpace(cfg.GetString(chatconfig.ClientSecret)),
		authURL:  cfg.GetString(chatconfig.AuthURL),
		tokenURL: cfg.GetString(chatconfig.TokenURL),
		client:   link.Client(0), keys: map[string]*wire.Keys{}, senders: map[string]string{}, users: map[string]*wire.Token{},
		pending: map[string]signIn{}, done: make(chan struct{}), typing: map[string]string{}, status: map[string]string{}}
	// Card actions require the HTTP endpoint URL for push apps, or any identifier for Pub/Sub apps.
	a.function = "icebath"
	if strings.HasPrefix(a.audience, "https://") {
		a.function = a.audience
	}
	if err := a.load(cfg.GetString(chatconfig.ServiceAccount)); err != nil {
		return nil, err
	}
	a.tokenURI = strs.Filled(a.account.TokenURI, chatconfig.DefaultTokenURL)
	a.token = &wire.Token{Fetch: a.signIn}
	if _, err := a.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 {
			return nil, fmt.Errorf("Google rejected the service account key: %s. Create a new key and update Service account in "+
				"/settings google chat.", strs.Line(failed.Body))
		}
		return nil, fmt.Errorf("Unable to reach Google to authenticate the app: %w. Check your internet connection.", err)
	}
	if name := strings.TrimSpace(cfg.GetString(chatconfig.Subscription)); name != "" {
		a.subscription = name
		if !strings.HasPrefix(name, "projects/") {
			project := strs.Filled(strings.TrimSpace(cfg.GetString(chatconfig.Project)), a.account.Project)
			if project == "" {
				return nil, errors.New("Subscription uses a short name without a project ID. Set Project in " +
					"/settings google chat.")
			}
			a.subscription = "projects/" + project + "/subscriptions/" + name
		}
		if err := a.call(ctx, http.MethodGet, a.pubsub+"/v1/"+a.subscription, nil, nil); err != nil {
			return nil, a.unreadable(err)
		}
	}
	if a.audience != "" {
		mux := http.NewServeMux()
		mux.HandleFunc(cfg.GetString(chatconfig.EventsPath), a.Posted)
		var err error
		if a.address, err = link.Serve(cfg.GetString(chatconfig.EventsListen), link.Written(chatconfig.EventsListen), mux); err != nil {
			return nil, err
		}
	}
	running, stop := context.WithCancel(link.Context())
	a.stop = stop
	if a.subscription == "" {
		close(a.done)
		return a, nil
	}
	go a.pull(running)
	return a, nil
}

// unreadable formats an actionable error when reading the Pub/Sub subscription fails.
func (a *app) unreadable(err error) error {
	failed, ok := errors.AsType[*wire.Error](err)
	switch {
	case ok && failed.Status == http.StatusNotFound:
		return fmt.Errorf("Pub/Sub subscription %s was not found. Check Subscription in /settings google chat.", a.subscription)
	case ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusUnauthorized):
		return fmt.Errorf("Service account %s lacks permission to read %s. Grant it the Pub/Sub Subscriber role on the subscription.",
			a.account.Email, a.subscription)
	}
	return fmt.Errorf("Failed to read subscription %s: %w. Retrying after backoff.", a.subscription, err)
}

// load parses the service account JSON key from raw JSON or a file path.
func (a *app) load(value string) error {
	value = strings.TrimSpace(value)
	data := []byte(value)
	if !strings.HasPrefix(value, "{") {
		var err error
		if data, err = os.ReadFile(fsx.ExpandHome(value)); err != nil {
			return fmt.Errorf("Unable to read the service account key file: %w. Check Service account in /settings google chat.",
				err)
		}
	}
	if err := json.Unmarshal(data, &a.account); err != nil || a.account.Email == "" || a.account.Key == "" {
		return errors.New("Invalid service account JSON key. Download a fresh JSON key from Google Cloud.")
	}
	block, _ := pem.Decode([]byte(a.account.Key))
	if block == nil {
		return errors.New("Service account key is missing a PEM private key.")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return errors.New("Unable to parse the service account private key.")
		}
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return errors.New("Unsupported service account private key type; an RSA key is required.")
	}
	a.key = key
	return nil
}

// signIn exchanges a signed JWT assertion for a service account access token.
func (a *app) signIn(ctx context.Context) (string, time.Duration, error) {
	now := time.Now()
	assertion, err := wire.Sign(wire.Claims{"iss": a.account.Email, "scope": botScopes, "aud": a.tokenURI, "iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix()}, a.key, a.account.KeyID)
	if err != nil {
		return "", 0, err
	}
	return a.grant(ctx, a.tokenURI, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}})
}

// grant posts an OAuth token request and returns the access token and its lifetime.
func (a *app) grant(ctx context.Context, address string, form url.Values) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var granted struct {
		Token   string `json:"access_token"`
		Seconds int    `json:"expires_in"`
	}
	if err := wire.Do(a.client, request, &granted); err != nil {
		return "", 0, err
	}
	return granted.Token, time.Duration(granted.Seconds) * time.Second, nil
}

// call sends an authenticated API request using the app's service account token.
func (a *app) call(ctx context.Context, method, address string, body, out any) error {
	return a.as(ctx, a.token, method, address, body, out)
}

// as sends an authenticated API request with the given token, refreshing once on 401.
func (a *app) as(ctx context.Context, token *wire.Token, method, address string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	for try := 0; ; try++ {
		bearer, err := token.Get(ctx)
		if err != nil {
			return err
		}
		err = wire.JSON(ctx, a.client, method, address, http.Header{"Authorization": {"Bearer " + bearer}}, body, out)
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized && try == 0 {
			token.Drop()
			continue
		}
		return err
	}
}

// pull streams and acknowledges messages from the Pub/Sub subscription until canceled or access is lost.
func (a *app) pull(ctx context.Context) {
	defer close(a.done)
	failed := 0
	for ctx.Err() == nil {
		var pulled struct {
			Received []struct {
				AckID   string `json:"ackId"`
				Message struct {
					Data string `json:"data"`
				} `json:"message"`
			} `json:"receivedMessages"`
		}
		reading, cancel := context.WithTimeout(ctx, pullLimit)
		bearer, err := a.token.Get(reading)
		if err == nil {
			err = wire.JSON(reading, a.client, http.MethodPost, a.pubsub+"/v1/"+a.subscription+":pull",
				http.Header{"Authorization": {"Bearer " + bearer}}, map[string]any{"maxMessages": pullBatch}, &pulled)
		}
		cancel()
		if ctx.Err() != nil {
			return
		}
		// Timeout with no messages is expected during long-polling.
		if err != nil && !errors.Is(err, context.DeadlineExceeded) {
			if answer, ok := errors.AsType[*wire.Error](err); ok {
				switch answer.Status {
				case http.StatusUnauthorized:
					a.token.Drop()
				case http.StatusNotFound, http.StatusForbidden:
					a.link.Lost(a.unreadable(err))
					return
				}
			}
			failed++
			wait := wire.Backoff(failed, time.Minute)
			a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("Failed to pull Pub/Sub subscription")
			if !wire.Sleep(ctx, wait) {
				return
			}
			continue
		}
		failed = 0
		var done []string
		for _, received := range pulled.Received {
			if data, err := base64.StdEncoding.DecodeString(received.Message.Data); err == nil {
				a.event(data)
			}
			done = append(done, received.AckID)
		}
		if len(done) > 0 {
			if err := a.call(ctx, http.MethodPost, a.pubsub+"/v1/"+a.subscription+":acknowledge", map[string]any{"ackIds": done}, nil); err != nil {
				a.link.Log().Warn().Err(err).Msg("Failed to acknowledge Pub/Sub messages")
			}
		}
	}
}

// published returns the cached JWKS key set for path.
func (a *app) published(path string) *wire.Keys {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keys[path] == nil {
		a.keys[path] = &wire.Keys{URL: a.keysBase + path, Client: a.client}
	}
	return a.keys[path]
}

// admit verifies the Google Chat bearer JWT against the expected signer and audience.
func (a *app) admit(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("missing bearer token")
	}
	issuer := wire.Peek(token).Text("iss")
	if issuer == a.signer {
		claims, err := a.published("/service_accounts/v1/jwk/"+url.PathEscape(a.signer)).Verify(ctx, token)
		if err != nil {
			return err
		}
		if !claims.For(a.audience) {
			return errors.New("token audience mismatch")
		}
		return nil
	}
	if issuer != "https://accounts.google.com" && issuer != "accounts.google.com" {
		return errors.New("token was not issued by Google")
	}
	claims, err := a.published("/oauth2/v3/certs").Verify(ctx, token)
	if err != nil {
		return err
	}
	verified, _ := claims["email_verified"].(bool)
	if !claims.For(a.audience) || claims.Text("email") != a.signer || !verified {
		return errors.New("token is not authorized for this app")
	}
	return nil
}

// Posted handles an incoming Google Chat HTTP webhook request.
func (a *app) Posted(w http.ResponseWriter, r *http.Request) {
	if a.audience == "" {
		http.Error(w, "This app uses Pub/Sub and does not accept HTTP posts.", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil || r.Method != http.MethodPost {
		http.Error(w, "Method not allowed; send a POST request.", http.StatusBadRequest)
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	if err := a.admit(r.Context(), token); err != nil {
		a.link.Log().Warn().Err(err).Msg("Rejected unauthenticated Google Chat webhook request")
		http.Error(w, "Invalid or unauthorized Google Chat bearer token.", http.StatusUnauthorized)
		return
	}
	a.event(body)
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}

// Identity returns the bot's service account identity.
func (a *app) Identity() gateway.Person {
	return gateway.Person{ID: a.account.Email, Name: a.account.Email, Bot: true}
}

func (a *app) Close() error {
	a.stop()
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}
