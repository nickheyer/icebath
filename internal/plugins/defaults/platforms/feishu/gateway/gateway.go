package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	feishuconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/feishu/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds
const messageLimit = 8000

const callLimit = 60 * time.Second

// How many of the bot's own messages, people's names and threads are remembered
const mostKnown = 2000

// Codes the open platform answers with for a token it no longer takes
var staleToken = map[int]bool{99991661: true, 99991663: true, 99991668: true, 99991664: true}

const hint = "You are in Feishu, which is called Lark outside China. Markdown is shown: bold, italic, struck text, links, lists, quotes, " +
	"headings, code and blocks of code; tables are shown as a block of plain text. To send a file, put MEDIA:/absolute/path on a line of " +
	"its own: images show in the chat, an .opus file with [[audio_as_voice]] is sent as a voice message, an .mp4 as a video, and other " +
	"files as documents. In the comments of a document your reply is posted as plain text."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:        feishuconfig.Name,
		Title:       "Feishu",
		About:       "A bot of yours in Feishu or Lark",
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

// An answer of the open platform that is no success
type apiError struct {
	Code    int
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Feishu answered %d: %s", e.Code, e.Message)
}

// An answer of the open platform that is no success, as the agent's tools of Feishu tell of it
type Refused = apiError

// What the bot does with documents beside chatting, which the agent's tools of Feishu ask of the profile's connection
type Documents interface {
	// Calls the open platform with the bot's token and gives what the answer holds under data, or the *Refused it answered with
	Call(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error)
}

func (b *bot) Call(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	var data json.RawMessage
	if err := b.call(ctx, method, path, query, body, &data); err != nil {
		return nil, err
	}
	return data, nil
}

// What is remembered of a message the bot posted
type posted struct {
	chat gateway.Chat
	// The message is a card, which is changed another way than text and as often as needed
	card bool
	// How often its text was changed, which Feishu allows twenty times
	edits int
}

// A profile's bot in Feishu or Lark
type bot struct {
	link                     *gateway.Link
	domain, app, secret      string
	encryptKey, verification string
	client                   *http.Client
	token                    *wire.Token
	// Who the bot is on the platform
	id, name string
	// Address of this computer the platform's posts are taken on, and whether the bot hears by posts at all rather than over the
	// connection it keeps open
	address string
	hooked  bool

	mu sync.Mutex
	// The bot's own messages of late, and the order they were posted in
	sent  map[string]*posted
	order []string
	// Names of people and titles of chats, read from the platform once
	names map[string]string
	// A message of each thread that was heard from, which a reply into the thread answers
	threads map[string]string
	// Marks the bot set on messages, by message and emoji, each the id that takes it off
	marks map[string]string
	// Comments that are on a whole document, by their ids: a reply to one stands as a comment of its own
	whole map[string]bool
	stop  context.CancelFunc
	done  chan struct{}
}

// Signs the bot in, which says whether the platform takes the app's secret, and starts hearing the way the settings say
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, domain: strings.TrimRight(strs.Filled(cfg.GetString(feishuconfig.Domain), feishuconfig.FeishuDomain), "/"),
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
			return nil, fmt.Errorf("Feishu does not take the app's id and secret: %s. Check them in /settings feishu, and that the app has "+
				"its bot turned on.", failed.Message)
		}
		return nil, fmt.Errorf("Feishu can't be reached at %s: %w. Check Address in /settings feishu.", b.domain, err)
	}
	b.id, b.name = info.Bot.OpenID, info.Bot.Name
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	if cfg.GetString(feishuconfig.Connection) == feishuconfig.Webhook {
		// A post proves whose it is by its encryption or by the word it carries, so one of the two is needed to take any
		if b.encryptKey == "" && b.verification == "" {
			stop()
			return nil, errors.New("Feishu's posts can't be told from anyone else's. Set Encrypt key or Verification token in /settings feishu.")
		}
		mux := http.NewServeMux()
		b.hooked = true
		mux.HandleFunc(strs.Filled(cfg.GetString(feishuconfig.WebhookPath), "/feishu/webhook"), b.Posted)
		var err error
		if b.address, err = link.Serve(cfg.GetString(feishuconfig.WebhookListen), link.Written(feishuconfig.WebhookListen),
			mux); err != nil {
			stop()
			return nil, err
		}
		close(b.done)
		return b, nil
	}
	// The first socket is opened here, so an app that may not open one fails the connection with why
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

// Asks the platform for a token of the app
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

// Calls the open platform with the bot's token and reads the whole answer into out, once more with a new token when the platform no
// longer takes the one kept. An answer whose code is no success is an *apiError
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
		// The platform says what went wrong in the body of an answer that is no success too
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
			return errors.New("Feishu answered with something that can't be read.")
		}
		if staleToken[status.Code] && try == 0 {
			b.token.Drop()
			continue
		}
		if status.Code != 0 {
			return &apiError{Code: status.Code, Message: strs.Filled(status.Message, "no reason given")}
		}
		if out != nil {
			return json.Unmarshal(answer, out)
		}
		return nil
	}
}

// Calls the open platform and reads what the answer holds under data into out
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

// Remembers a message as the bot's own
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

// What a person is called, asked of the platform once; empty when the app has no leave to read it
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

// What a chat is called, asked of the platform once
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

// Remembers what a person or a chat is called, all of it forgotten once too many are remembered
func (b *bot) keep(id, name string) {
	b.mu.Lock()
	if len(b.names) >= mostKnown {
		clear(b.names)
	}
	b.names[id] = name
	b.mu.Unlock()
}

// What the platform tells of a chat: its name, and whether it is a chat with one person; a thread of comments on a document as the
// document it is on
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

// The chats the bot is in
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
