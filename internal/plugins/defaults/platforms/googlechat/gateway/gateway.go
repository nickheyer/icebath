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

// Most a message holds
const messageLimit = 4000

// Longest a call of Google's may take, and how long one read of the subscription waits for something to arrive
const (
	callLimit = 60 * time.Second
	pullLimit = 2 * time.Minute
)

// Largest post of Google's that is read, and how many queued events one read takes
const (
	maxPost   = 4 << 20
	pullBatch = 20
)

// What the service account may do with its token, and what a person's sign-in lets the agent do as them
const (
	botScopes = "https://www.googleapis.com/auth/chat.bot https://www.googleapis.com/auth/pubsub"
	userScope = "https://www.googleapis.com/auth/chat.messages.create"
)

const hint = "You are in Google Chat. Bold, italic, struck text, code, blocks of code and links are shown; headings become bold lines " +
	"and tables are shown as a block of plain text. Keep replies short. To send a file, put MEDIA:/absolute/path on a line of its own: " +
	"it is sent as the person you answer once they allowed that by writing /setup-files, and a picture with a public address is " +
	"shown without that."

// Markdown as Google Chat shows it, whose links are written in angle brackets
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
		About:   "A Chat app of yours in Google Workspace",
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

// The key of a service account as Google hands it out
type serviceAccount struct {
	Email    string `json:"client_email"`
	Key      string `json:"private_key"`
	KeyID    string `json:"private_key_id"`
	TokenURI string `json:"token_uri"`
	Project  string `json:"project_id"`
}

// A profile's Chat app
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
	// Token the app acts with as its service account
	token *wire.Token
	// Keys Google signs its posts with, by the address they are published at
	keys map[string]*wire.Keys
	// Address of this computer Google's posts are taken on
	address string

	mu sync.Mutex
	// Address of the person who wrote last in each chat, as whom a file for the chat is sent
	senders map[string]string
	// Tokens of the people who allowed the agent to send files as them, by their addresses
	users map[string]*wire.Token
	// Sign-ins that were started and wait for the code Google gives the person
	pending map[string]signIn
	stop    context.CancelFunc
	done    chan struct{}
	// The messages that say a reply is being written by chat, empty while one is posted, and what the bot does now in each chat, which
	// such a message says in place of the thinking words
	typing map[string]string
	status map[string]string
}

// Reads the service account's key, signs the app in, which says whether Google takes the key, and starts reading the subscription or
// taking Google's posts
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	a := &app{link: link, api: strings.TrimRight(strs.Filled(cfg.GetString(chatconfig.APIURL), chatconfig.DefaultAPIURL), "/"),
		pubsub:   strings.TrimRight(strs.Filled(cfg.GetString(chatconfig.PubSubURL), chatconfig.DefaultPubSubURL), "/"),
		keysBase: strings.TrimRight(strs.Filled(cfg.GetString(chatconfig.KeysURL), chatconfig.DefaultKeysURL), "/"),
		audience: strings.TrimSpace(cfg.GetString(chatconfig.EventsAudience)),
		signer:   strs.Filled(strings.TrimSpace(cfg.GetString(chatconfig.EventsSigner)), chatconfig.DefaultSigner),
		clientID: strings.TrimSpace(cfg.GetString(chatconfig.ClientID)), clientSecret: strings.TrimSpace(cfg.GetString(chatconfig.ClientSecret)),
		authURL:  strs.Filled(cfg.GetString(chatconfig.AuthURL), chatconfig.DefaultAuthURL),
		tokenURL: strs.Filled(cfg.GetString(chatconfig.TokenURL), chatconfig.DefaultTokenURL),
		client:   link.Client(0), keys: map[string]*wire.Keys{}, senders: map[string]string{}, users: map[string]*wire.Token{},
		pending: map[string]signIn{}, done: make(chan struct{}), typing: map[string]string{}, status: map[string]string{}}
	// A choice of a card names what Google calls when it is pressed: the address of an app Google posts to, any name for one it queues for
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
			return nil, fmt.Errorf("Google does not take the service account's key: %s. Make a new key and put it into Service account in "+
				"/settings google chat.", strs.Line(failed.Body))
		}
		return nil, fmt.Errorf("Google can't be reached to sign the app in: %w. Check that this computer reaches the internet.", err)
	}
	if name := strings.TrimSpace(cfg.GetString(chatconfig.Subscription)); name != "" {
		a.subscription = name
		if !strings.HasPrefix(name, "projects/") {
			project := strs.Filled(strings.TrimSpace(cfg.GetString(chatconfig.Project)), a.account.Project)
			if project == "" {
				return nil, errors.New("The subscription is named by its short name and no project is known. Set Project in " +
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
		mux.HandleFunc(strs.Filled(cfg.GetString(chatconfig.EventsPath), "/googlechat/events"), a.Posted)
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

// Why the subscription can't be read, in words that say what to do about it
func (a *app) unreadable(err error) error {
	failed, ok := errors.AsType[*wire.Error](err)
	switch {
	case ok && failed.Status == http.StatusNotFound:
		return fmt.Errorf("There is no Pub/Sub subscription %s. Check Subscription in /settings google chat.", a.subscription)
	case ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusUnauthorized):
		return fmt.Errorf("The service account %s may not read %s. Grant it the role Pub/Sub Subscriber on the subscription.",
			a.account.Email, a.subscription)
	}
	return fmt.Errorf("The subscription %s can't be read: %w. It is read again after a wait.", a.subscription, err)
}

// Reads the key of the service account: the JSON itself, or the file the setting names
func (a *app) load(value string) error {
	value = strings.TrimSpace(value)
	data := []byte(value)
	if !strings.HasPrefix(value, "{") {
		var err error
		if data, err = os.ReadFile(fsx.ExpandHome(value)); err != nil {
			return fmt.Errorf("The file of the service account's key can't be read: %w. Check Service account in /settings google chat.",
				err)
		}
	}
	if err := json.Unmarshal(data, &a.account); err != nil || a.account.Email == "" || a.account.Key == "" {
		return errors.New("The service account's key is not the JSON Google hands out for one. Download the key again as JSON.")
	}
	block, _ := pem.Decode([]byte(a.account.Key))
	if block == nil {
		return errors.New("The service account's key holds no private key.")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		if parsed, err = x509.ParsePKCS1PrivateKey(block.Bytes); err != nil {
			return errors.New("The private key of the service account can't be read.")
		}
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return errors.New("The private key of the service account is of a kind Google does not sign with.")
	}
	a.key = key
	return nil
}

// Asks Google for a token of the service account, against a claim the account's key signs
func (a *app) signIn(ctx context.Context) (string, time.Duration, error) {
	now := time.Now()
	assertion, err := wire.Sign(wire.Claims{"iss": a.account.Email, "scope": botScopes, "aud": a.tokenURI, "iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix()}, a.key, a.account.KeyID)
	if err != nil {
		return "", 0, err
	}
	return a.grant(ctx, a.tokenURI, url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"}, "assertion": {assertion}})
}

// Posts a form to an address of Google's that hands out tokens and gives the token with how long it is good for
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

// Calls Google with the app's token, once more with a new token when Google no longer takes the one kept
func (a *app) call(ctx context.Context, method, address string, body, out any) error {
	return a.as(ctx, a.token, method, address, body, out)
}

// Calls Google with a token, the app's or a person's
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

// Reads the subscription until the connection ends: each event is handled and then taken off the queue, and a read that fails is tried
// again after a wait. A subscription that is gone, or that the app may no longer read, ends the connection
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
		// A read that waited its whole time with nothing to hear is no failure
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
			a.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The subscription could not be read")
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
				a.link.Log().Warn().Err(err).Msg("Events that were read could not be taken off the subscription")
			}
		}
	}
}

// The keys published at an address of Google's
func (a *app) published(path string) *wire.Keys {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keys[path] == nil {
		a.keys[path] = &wire.Keys{URL: a.keysBase + path, Client: a.client}
	}
	return a.keys[path]
}

// Checks the token a post carries: signed by Google as the service account Chat posts as, and meant for this app. An app set to name
// its address gets a token of Google's sign-in that names the account, and one set to name its project a token the account signed itself
func (a *app) admit(ctx context.Context, token string) error {
	if token == "" {
		return errors.New("the post carries no token")
	}
	issuer := wire.Peek(token).Text("iss")
	if issuer == a.signer {
		claims, err := a.published("/service_accounts/v1/jwk/"+url.PathEscape(a.signer)).Verify(ctx, token)
		if err != nil {
			return err
		}
		if !claims.For(a.audience) {
			return errors.New("the token is meant for another app")
		}
		return nil
	}
	if issuer != "https://accounts.google.com" && issuer != "accounts.google.com" {
		return errors.New("the token is not Google's")
	}
	claims, err := a.published("/oauth2/v3/certs").Verify(ctx, token)
	if err != nil {
		return err
	}
	verified, _ := claims["email_verified"].(bool)
	if !claims.For(a.audience) || claims.Text("email") != a.signer || !verified {
		return errors.New("the token is not Google Chat's for this app")
	}
	return nil
}

// Takes one post of Google's, which must carry a token Google signed for this app. An app that reads its queue alone, with nobody
// named that Google's posts are meant for, takes none
func (a *app) Posted(w http.ResponseWriter, r *http.Request) {
	if a.audience == "" {
		http.Error(w, "This app reads Google's queue and takes no posts.", http.StatusNotFound)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil || r.Method != http.MethodPost {
		http.Error(w, "Google Chat posts here.", http.StatusBadRequest)
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	if err := a.admit(r.Context(), token); err != nil {
		a.link.Log().Warn().Err(err).Msg("A post that was not Google Chat's was turned away")
		http.Error(w, "The token is not Google Chat's for this app.", http.StatusUnauthorized)
		return
	}
	a.event(body)
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, "{}")
}

// The app as the account of its service it is signed in with, which no other app has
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
