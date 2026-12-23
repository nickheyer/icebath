package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	feishuconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit is the maximum character length per Feishu message before splitting.
const messageLimit = 8000

const callLimit = 60 * time.Second

// Maximum cached entries for sent messages, user/chat names, threads, and reactions.
const mostKnown = 2000

// Feishu API error codes indicating an expired or invalid tenant access token.
var staleToken = []int{99991661, 99991663, 99991668, 99991664}

const hint = "You are in Feishu (called Lark outside China). Markdown renders: bold, italic, strikethrough, links, lists, quotes, " +
	"headings, inline code, and code blocks. Tables render as plain text. To attach a file, put MEDIA:/absolute/path on its own line: " +
	"images display inline, .opus files with [[audio_as_voice]] send as voice messages, .mp4 files send as videos, and other files " +
	"send as documents. Document comment replies are posted as plain text."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:        feishuconfig.Name,
		Title:       "Feishu",
		About:       "Your Feishu or Lark bot",
		VoiceFormat: "ogg",
		Limit:       messageLimit,
		Render:      func(markdown string) string { return markup.Render(markdown, markup.Tableless) },
		Buttons:     true,
		Hint:        hint,
		Access:      feishuconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(feishuconfig.AppID)) != "" && strings.TrimSpace(cfg.GetString(feishuconfig.AppSecret)) != ""
		},
		Connect: connect,
	})
}

// apiError represents a non-zero status code returned by the Feishu API.
type apiError struct {
	Code    int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Feishu API error %d: %s", e.Code, e.Message)
}

// Refused represents a Feishu API error returned to Feishu document tools.
type Refused = apiError

// Documents provides authenticated Feishu API access for Feishu document tools.
type Documents interface {
	// Call invokes a Feishu Open API endpoint and returns the raw JSON data field, or *Refused on API errors.
	Call(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error)
}

func (b *bot) Call(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	var data json.RawMessage
	if err := b.call(ctx, method, path, query, body, &data); err != nil {
		return nil, err
	}
	return data, nil
}

// posted tracks metadata for a message sent by the bot.
type posted struct {
	chat gateway.Chat
	// Interactive cards are patched via PATCH without the 20-edit limit on text posts.
	card bool
	// Edit count for non-card messages (Feishu allows up to 20).
	edits int
}

// bot manages a Feishu/Lark gateway connection.
type bot struct {
	link                     *gateway.Link
	domain, app, secret      string
	encryptKey, verification string
	client                   *http.Client
	token                    *wire.Token
	// Bot identity returned by /open-apis/bot/v3/info.
	id, name string
	// Bound webhook listener address (when using a dedicated server) and webhook mode flag.
	address string
	hooked  bool

	mu sync.Mutex
	// Recently sent messages and FIFO eviction order.
	sent  map[string]*posted
	order []string
	// Cached user display names and chat titles.
	names map[string]string
	// Latest message ID per thread ID, used as the reply target for thread replies.
	threads map[string]string
	// Reaction IDs created by this bot keyed by "<messageID> <emojiType>".
	marks map[string]string
	// Comment IDs known to target whole documents rather than quoted text.
	whole map[string]bool
	stop  context.CancelFunc
	done  chan struct{}
}

// connect authenticates the Feishu app and starts either the webhook server or the WebSocket listener.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, domain: strings.TrimRight(cfg.GetString(feishuconfig.Domain), "/"),
		app: strings.TrimSpace(cfg.GetString(feishuconfig.AppID)), secret: strings.TrimSpace(cfg.GetString(feishuconfig.AppSecret)),
		encryptKey:   strings.TrimSpace(cfg.GetString(feishuconfig.EncryptKey)),
		verification: strings.TrimSpace(cfg.GetString(feishuconfig.VerificationToken)), client: link.Client(0),
		sent: map[string]*posted{}, names: map[string]string{},
		threads: map[string]string{}, marks: map[string]string{}, whole: map[string]bool{}, done: make(chan struct{})}
	b.token = &wire.Token{Fetch: b.signIn}
	var info struct {
		Bot struct {
			Name   string `json:"app_name"`
			OpenID string `json:"open_id"`
		} `json:"bot"`
	}
	if err := b.raw(ctx, http.MethodGet, "/open-apis/bot/v3/info", nil, nil, &info); err != nil {
		if failed, ok := errors.AsType[*apiError](err); ok {
			return nil, fmt.Errorf("Feishu rejected app credentials: %s. Check them in /settings feishu and ensure the app's bot "+
				"capability is enabled.", failed.Message)
		}
		return nil, fmt.Errorf("Could not reach Feishu at %s: %w. Check Address in /settings feishu.", b.domain, err)
	}
	b.id, b.name = info.Bot.OpenID, info.Bot.Name
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	if cfg.GetString(feishuconfig.Connection) == feishuconfig.Webhook {
		// Require at least one webhook verification mechanism.
		if b.encryptKey == "" && b.verification == "" {
			stop()
			return nil, errors.New("Cannot verify Feishu webhook requests. Set Encryption key or Verification token in /settings feishu.")
		}
		mux := http.NewServeMux()
		b.hooked = true
		mux.HandleFunc(cfg.GetString(feishuconfig.WebhookPath), b.Posted)
		var err error
		if b.address, err = link.Serve(cfg.GetString(feishuconfig.WebhookListen), link.Written(feishuconfig.WebhookListen),
			mux); err != nil {
			stop()
			return nil, err
		}
		link.ServedOwn(b.address, cfg.GetString(feishuconfig.WebhookPath))
		close(b.done)
		return b, nil
	}
	// Dial the initial WebSocket synchronously so connection/permission errors surface immediately.
	opened, settings, err := b.dial(ctx)
	if err != nil {
		stop()
		return nil, err
	}
	go func() {
		defer close(b.done)
		b.listen(running, opened, settings)
	}()
	return b, nil
}

// signIn requests a tenant access token from Feishu.
func (b *bot) signIn(ctx context.Context) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var granted struct {
		Code    int    `json:"code"`
		Message string `json:"msg"`
		Token   string `json:"tenant_access_token"`
		Seconds int    `json:"expire"`
	}
	err := wire.JSON(ctx, b.client, http.MethodPost, b.domain+"/open-apis/auth/v3/tenant_access_token/internal", nil,
		map[string]string{"app_id": b.app, "app_secret": b.secret}, &granted)
	if err != nil {
		return "", 0, err
	}
	if granted.Code != 0 {
		return "", 0, &apiError{Code: granted.Code, Message: granted.Message}
	}
	return granted.Token, time.Duration(granted.Seconds) * time.Second, nil
}

// raw executes an authenticated Feishu API request, refreshing expired tokens once and returning *apiError on non-zero status codes.
func (b *bot) raw(ctx context.Context, method, path string, query url.Values, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	address := b.domain + path
	if len(query) > 0 {
		address += "?" + query.Encode()
	}
	for try := 0; ; try++ {
		bearer, err := b.token.Get(ctx)
		if err != nil {
			return err
		}
		var answer json.RawMessage
		err = wire.JSON(ctx, b.client, method, address, http.Header{"Authorization": {"Bearer " + bearer}}, body, &answer)
		// Parse Feishu error details from HTTP error response bodies too.
		if failed, ok := errors.AsType[*wire.Error](err); ok {
			answer = json.RawMessage(failed.Body)
		} else if err != nil {
			return err
		}
		var status struct {
			Code    int    `json:"code"`
			Message string `json:"msg"`
		}
		if json.Unmarshal(answer, &status) != nil {
			if err != nil {
				return err
			}
			return errors.New("Feishu returned unreadable JSON.")
		}
		if slices.Contains(staleToken, status.Code) && try == 0 {
			b.token.Drop()
			continue
		}
		if status.Code != 0 {
			return &apiError{Code: status.Code, Message: strs.Filled(status.Message, "unknown error")}
		}
		if out != nil {
			return json.Unmarshal(answer, out)
		}
		return nil
	}
}

// call invokes a Feishu API endpoint and unmarshals its data field into out.
func (b *bot) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	var answer struct {
		Data json.RawMessage `json:"data"`
	}
	if err := b.raw(ctx, method, path, query, body, &answer); err != nil {
		return err
	}
	if out != nil && len(answer.Data) > 0 {
		return json.Unmarshal(answer.Data, out)
	}
	return nil
}

func (b *bot) Identity() gateway.Person {
	return gateway.Person{ID: b.id, Name: b.name, Bot: true}
}

func (b *bot) Close() error {
	b.stop()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// remember caches a sent message ID in FIFO order.
func (b *bot) remember(id string, chat gateway.Chat, card bool) {
	if id == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.sent[id] = &posted{chat: chat, card: card}
	if b.order = append(b.order, id); len(b.order) > mostKnown {
		delete(b.sent, b.order[0])
		b.order = b.order[1:]
	}
}

// called returns a cached or fetched user display name, or "" if the app lacks contact read permission.
func (b *bot) called(ctx context.Context, openID string) string {
	if openID == "" {
		return ""
	}
	b.mu.Lock()
	name, ok := b.names[openID]
	b.mu.Unlock()
	if ok {
		return name
	}
	var found struct {
		User struct {
			Name string `json:"name"`
		} `json:"user"`
	}
	b.call(ctx, http.MethodGet, "/open-apis/contact/v3/users/"+url.PathEscape(openID), url.Values{"user_id_type": {"open_id"}}, nil, &found)
	b.keep(openID, found.User.Name)
	return found.User.Name
}

// titled returns a cached or fetched chat title.
func (b *bot) titled(ctx context.Context, chat string) string {
	b.mu.Lock()
	name, ok := b.names[chat]
	b.mu.Unlock()
	if ok {
		return name
	}
	var found struct {
		Name string `json:"name"`
	}
	b.call(ctx, http.MethodGet, "/open-apis/im/v1/chats/"+url.PathEscape(chat), nil, nil, &found)
	b.keep(chat, found.Name)
	return found.Name
}

// keep caches a user or chat name, clearing the map if it reaches mostKnown.
func (b *bot) keep(id, name string) {
	b.mu.Lock()
	if len(b.names) >= mostKnown {
		clear(b.names)
	}
	b.names[id] = name
	b.mu.Unlock()
}

// Describe fetches chat metadata (title and DM vs. group kind) from Feishu.
func (b *bot) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	if strings.HasPrefix(id, documentPrefix) {
		return gateway.Chat{ID: id, Kind: gateway.Group}, nil
	}
	var found struct {
		Name string `json:"name"`
		Mode string `json:"chat_mode"`
	}
	if err := b.call(ctx, http.MethodGet, "/open-apis/im/v1/chats/"+url.PathEscape(id), nil, nil, &found); err != nil {
		return gateway.Chat{}, err
	}
	b.keep(id, found.Name)
	chat := gateway.Chat{ID: id, Kind: gateway.Group, Title: found.Name}
	if found.Mode == "p2p" {
		chat.Kind = gateway.Direct
	}
	return chat, nil
}

// Chats lists all group chats the bot has joined.
func (b *bot) Chats(ctx context.Context) ([]gateway.Chat, error) {
	var out []gateway.Chat
	for page := ""; ; {
		var listed struct {
			Items []struct {
				ID   string `json:"chat_id"`
				Name string `json:"name"`
			} `json:"items"`
			Next string `json:"page_token"`
			More bool   `json:"has_more"`
		}
		query := url.Values{"page_size": {"100"}}
		if page != "" {
			query.Set("page_token", page)
		}
		if err := b.call(ctx, http.MethodGet, "/open-apis/im/v1/chats", query, nil, &listed); err != nil {
			return nil, err
		}
		for _, item := range listed.Items {
			out = append(out, gateway.Chat{ID: item.ID, Kind: gateway.Group, Title: item.Name})
		}
		if page = listed.Next; !listed.More || page == "" {
			return out, nil
		}
	}
}
