package gateway

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	qqbotconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/qqbot/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds
const messageLimit = 4000

// Longest one call to QQ may take
const callLimit = 30 * time.Second

// What the bot asks to be told of: messages of chats with one person and of groups, the messages of guild channels that name it, the
// messages people write it in a guild, and the choices people tap
const intents = 1<<25 | 1<<30 | 1<<12 | 1<<26

// Kinds of frame the socket carries
const (
	opDispatch  = 0
	opHeartbeat = 1
	opIdentify  = 2
	opResume    = 6
	opReconnect = 7
	opInvalid   = 9
	opHello     = 10
)

// What ends the id of a chat that is no chat with one person: a group, a channel of a guild, and the messages a person of a guild
// writes the bot
const (
	inGroup   = "@group"
	inChannel = "@channel"
	inGuild   = "@dm"
)

// How long a code that makes a bot is waited on, how often it is asked about, and how many codes run out before the try is given up
const (
	bindLimit = 8 * time.Minute
	bindPause = 2 * time.Second
	mostCodes = 3
	bindDone  = 2
	bindOver  = 3
)

// How soon after it opened a socket that QQ closes counts as closed at once, how many such closes in a row say the bot may not connect,
// and how long a bot QQ found connecting too often waits before it tries again
const (
	quickClose  = 5 * time.Second
	quickCloses = 3
	rateWait    = time.Minute
)

// Codes the socket closes with that no later try mends: a bot that may not connect, be it for what it sent, its intents or a ban
var fatalCloses = map[int]string{4001: "the bot sent a frame of a kind QQ does not know", 4002: "the bot sent a frame QQ could not read",
	4010: "QQ knows no such shard of the bot", 4011: "the bot is in too many guilds for one connection",
	4012: "the bot speaks a version of QQ's API that QQ no longer takes", 4013: "the bot asks to be told of things it has no leave for",
	4014: "the bot asks to be told of things it has no leave for", 4914: "the bot is not published and may only be used in the sandbox",
	4915: "the bot is banned"}

// Whether the socket closed with a code that says QQ no longer knows the bot's session, which a new socket then can't go on from
func forgotten(code int) bool {
	return code == 4006 || code == 4007 || code >= 4900 && code < 4914
}

const hint = "You are on QQ. Keep replies short and conversational. Where the bot may write Markdown your formatting is shown, and " +
	"elsewhere your reply is sent as plain text. To send a file, put MEDIA:/absolute/path on a line of its own: images, videos and " +
	"voice messages show in the chat and other files arrive as documents."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    qqbotconfig.Name,
		Title:   "QQ",
		About:   "A bot of yours on QQ",
		Limit:   messageLimit,
		Render:  func(markdown string) string { return markup.Render(markdown, markup.Tableless) },
		Buttons: true,
		// QQ shows five rows of buttons, and a message of many choices has one choice to a row
		MostButtons: mostButtons,
		Hint:        hint,
		Access:      qqbotconfig.Shape,
		// Buttons go with Markdown alone, which the profile turns off for a bot QQ grants none, so its choices are then answered in words
		ChoicesOf: func(cfg *config.Config) (bool, int, bool) {
			return cfg.GetBool(qqbotconfig.Markdown), mostButtons, false
		},
		// A bot needs nothing set: one is made by a code once the app is turned on
		Ready:   func(*config.Config) bool { return true },
		Connect: connect,
	})
}

// What a bot is known by
type credentials struct {
	App    string `json:"app_id"`
	Secret string `json:"client_secret"`
}

// A profile's bot on QQ
type bot struct {
	link                  *gateway.Link
	api, tokenURL, portal string
	client                *http.Client
	token                 *wire.Token
	// The bot writes Markdown until QQ refuses it one
	markdown bool

	mu sync.Mutex
	credentials
	// Who the bot is, and what its socket goes on from after it fell
	id, name, session string
	sequence          int64
	// The last message of each chat, which showing that an answer is being written names, when that was last shown in each chat, and
	// the number each next message to a chat carries
	last    map[string]string
	typed   map[string]time.Time
	counter int
	stop    context.CancelFunc
	done    chan struct{}
}

// Takes the bot the settings name or the one that was made here before, else asks for a code to make one and tells the person to scan
// it, and then opens the socket the bot hears on
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, api: strings.TrimRight(strs.Filled(cfg.GetString(qqbotconfig.APIURL), qqbotconfig.DefaultAPIURL), "/"),
		tokenURL: strs.Filled(cfg.GetString(qqbotconfig.TokenURL), qqbotconfig.DefaultTokenURL),
		portal:   strings.TrimRight(strs.Filled(cfg.GetString(qqbotconfig.PortalURL), qqbotconfig.DefaultPortalURL), "/"),
		client:   link.Client(0), markdown: cfg.GetBool(qqbotconfig.Markdown), last: map[string]string{}, typed: map[string]time.Time{},
		counter: int(time.Now().UnixMilli() % sequences), done: make(chan struct{})}
	if cfg.GetBool(qqbotconfig.Sandbox) {
		b.api = strings.TrimRight(strs.Filled(cfg.GetString(qqbotconfig.SandboxURL), qqbotconfig.DefaultSandboxURL), "/")
	}
	b.App, b.Secret = strings.TrimSpace(cfg.GetString(qqbotconfig.AppID)), strings.TrimSpace(cfg.GetString(qqbotconfig.ClientSecret))
	if b.App == "" || b.Secret == "" {
		if data, err := os.ReadFile(b.kept()); err == nil {
			json.Unmarshal(data, &b.credentials)
		}
	}
	b.token = &wire.Token{Fetch: b.signIn}
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	if b.App == "" || b.Secret == "" {
		task, key, err := b.bind(ctx)
		if err != nil {
			stop()
			return nil, err
		}
		go func() {
			defer close(b.done)
			if !b.await(running, task, key) {
				return
			}
			conn, err := b.dial(running)
			if err != nil {
				b.lost(err)
				return
			}
			b.listen(running, conn)
		}()
		return b, nil
	}
	conn, err := b.dial(ctx)
	if err != nil {
		stop()
		if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
			return nil, fatal.Err
		}
		return nil, err
	}
	go func() {
		defer close(b.done)
		b.listen(running, conn)
	}()
	return b, nil
}

// File of the profile's folder a bot that was made here is kept in
func (b *bot) kept() string {
	return filepath.Join(b.link.Folder(), "bot.json")
}

// Says the connection fell for good, in the words of what no later try mends where the failure is one
func (b *bot) lost(err error) {
	if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
		err = fatal.Err
	}
	b.link.Lost(err)
}

// What QQ's portal answers every call with
type portalAnswer struct {
	Code    int    `json:"retcode"`
	Message string `json:"msg"`
	Data    struct {
		Task   string `json:"task_id"`
		Status int    `json:"status"`
		App    string `json:"bot_appid"`
		Secret string `json:"bot_encrypt_secret"`
		// The person who scanned the code, as the bot that was made knows them
		User string `json:"user_openid"`
	} `json:"data"`
}

// Calls QQ's portal, where a bot is made
func (b *bot) portalCall(ctx context.Context, path string, body any) (portalAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var answer portalAnswer
	if err := wire.JSON(ctx, b.client, http.MethodPost, b.portal+path, http.Header{"User-Agent": {"icebath"}}, body, &answer); err != nil {
		return answer, err
	}
	if answer.Code != 0 {
		return answer, fmt.Errorf("QQ answered %d: %s", answer.Code, strs.Filled(answer.Message, "no reason given"))
	}
	return answer, nil
}

// Asks QQ to make a bot once a code is scanned, tells the person where the code is, and gives the task with the key that the bot's
// secret comes encrypted with
func (b *bot) bind(ctx context.Context) (string, string, error) {
	raw := make([]byte, 32)
	rand.Read(raw)
	key := base64.StdEncoding.EncodeToString(raw)
	answer, err := b.portalCall(ctx, "/lite/create_bind_task", map[string]string{"key": key})
	if err != nil {
		return "", "", fmt.Errorf("QQ could not be asked for a code to make a bot with: %w", err)
	}
	if answer.Data.Task == "" {
		return "", "", errors.New("QQ gave no code to make a bot with.")
	}
	b.link.Tell("To make a QQ bot, open this address and scan the code it shows with QQ on your phone: " + b.portal +
		"/qqbot/openclaw/connect.html?task_id=" + url.QueryEscape(answer.Data.Task) + "&_wv=2&source=icebath")
	return answer.Data.Task, key, nil
}

// Waits for the person to scan the code and keeps the bot it makes; false when the connection ended or nobody scanned in time, which
// ends the connection so the next try asks for a new code
func (b *bot) await(ctx context.Context, task, key string) bool {
	deadline := time.Now().Add(bindLimit)
	renewed := 0
	give := func(err error) bool {
		b.link.Tell("")
		b.link.Lost(err)
		return false
	}
	for time.Now().Before(deadline) && ctx.Err() == nil {
		answer, err := b.portalCall(ctx, "/lite/poll_bind_result", map[string]string{"task_id": task})
		switch {
		case err != nil:
		case answer.Data.Status == bindOver:
			if renewed++; renewed > mostCodes {
				return give(errors.New("The code that makes a QQ bot ran out several times without being scanned. A new one comes with the next try."))
			}
			if task, key, err = b.bind(ctx); err != nil {
				return give(err)
			}
		case answer.Data.Status == bindDone:
			secret, err := opened(answer.Data.Secret, key)
			if err != nil || answer.Data.App == "" {
				return give(errors.New("QQ made the bot and its secret could not be read. A new code comes with the next try."))
			}
			b.mu.Lock()
			b.credentials = credentials{App: answer.Data.App, Secret: secret}
			data, _ := json.MarshalIndent(b.credentials, "", "  ")
			b.mu.Unlock()
			if err := fsx.Write(b.kept(), data, 0o600); err != nil {
				b.link.Log().Warn().Err(err).Msg("The QQ bot could not be kept, so one is made anew next time")
			}
			b.link.Tell("")
			// The id of whoever scanned the code is what the access settings of the app let them in by
			b.link.Log().Info().Str("app", answer.Data.App).Str("owner", answer.Data.User).Msg("The QQ bot is made")
			return true
		}
		if !wire.Sleep(ctx, bindPause) {
			return false
		}
	}
	if ctx.Err() == nil {
		give(errors.New("The code that makes a QQ bot was not scanned in time. A new one comes with the next try."))
	}
	return false
}

// Decrypts the secret of a bot that was made, which comes sealed with the key the task was asked with
func opened(sealed, key string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	secret, failed := base64.StdEncoding.DecodeString(key)
	if err != nil || failed != nil || len(raw) < 12+16 {
		return "", errors.New("the secret is not sealed the way QQ does")
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	plain, err := gcm.Open(nil, raw[:12], raw[12:], nil)
	if err != nil {
		return "", errors.New("the secret was sealed with another key")
	}
	return string(plain), nil
}

// Asks QQ for a token of the bot
func (b *bot) signIn(ctx context.Context) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	b.mu.Lock()
	body := map[string]string{"appId": b.App, "clientSecret": b.Secret}
	b.mu.Unlock()
	var granted struct {
		Token   string      `json:"access_token"`
		Seconds json.Number `json:"expires_in"`
		Code    int         `json:"code"`
		Message string      `json:"message"`
	}
	if err := wire.JSON(ctx, b.client, http.MethodPost, b.tokenURL, nil, body, &granted); err != nil {
		return "", 0, err
	}
	if granted.Token == "" {
		return "", 0, &wire.Fatal{Err: fmt.Errorf("QQ does not take the bot's app id and secret: %s. Check them in /settings qq.",
			strs.Filled(granted.Message, "no reason given"))}
	}
	seconds, _ := granted.Seconds.Int64()
	return granted.Token, time.Duration(max(seconds, 60)) * time.Second, nil
}

// An answer of QQ's API that is no success
type refusal struct {
	Status int
	// The code QQ names the failure by, and the one of its business it names some failures by besides
	Code    int    `json:"code"`
	Biz     int    `json:"err_code"`
	Message string `json:"message"`
}

func (r *refusal) Error() string {
	return fmt.Sprintf("QQ answered %d: %s", r.code(), strs.Filled(r.Message, http.StatusText(r.Status)))
}

// The code the failure is known by, that of QQ's business before its usual one
func (r *refusal) code() int {
	if r.Biz != 0 {
		return r.Biz
	}
	return r.Code
}

// Calls QQ's API with the bot's token, once more with a new token when QQ no longer takes the one kept
func (b *bot) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	for try := 0; ; try++ {
		token, err := b.token.Get(ctx)
		if err != nil {
			return err
		}
		err = wire.JSON(ctx, b.client, method, b.api+path, http.Header{"Authorization": {"QQBot " + token}}, body, out)
		failed, ok := errors.AsType[*wire.Error](err)
		if !ok {
			return err
		}
		if failed.Status == http.StatusUnauthorized && try == 0 {
			b.token.Drop()
			continue
		}
		said := &refusal{Status: failed.Status}
		json.Unmarshal([]byte(failed.Body), said)
		return said
	}
}

func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: strs.Filled(b.id, b.App), Name: strs.Filled(b.name, "QQ bot"), Bot: true}
}

func (b *bot) Close() error {
	b.stop()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// Asks QQ where the bot's socket is and opens it
func (b *bot) dial(ctx context.Context) (*websocket.Conn, error) {
	var where struct {
		URL string `json:"url"`
	}
	if err := b.call(ctx, http.MethodGet, "/gateway", nil, &where); err != nil {
		if _, fatal := errors.AsType[*wire.Fatal](err); fatal {
			return nil, err
		}
		return nil, fmt.Errorf("QQ could not be asked for the bot's connection: %w", err)
	}
	if where.URL == "" {
		return nil, errors.New("QQ named no address for the bot's connection.")
	}
	conn, err := wire.Dial(ctx, b.link.Env(), where.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("The connection to QQ could not be opened: %w", err)
	}
	return conn, nil
}

// Hears on the socket until the connection ends, opening a new one after a wait each time it falls. A socket QQ closed for a reason no
// later try mends ends the connection, as do sockets QQ keeps closing as soon as they open. A socket closed for its token is opened
// again with a new one, one closed for a session QQ forgot says who the bot is anew, and one closed for connecting too often waits first
func (b *bot) listen(ctx context.Context, conn *websocket.Conn) {
	quick := 0
	for {
		began := time.Now()
		err := b.serve(ctx, conn)
		conn.Close()
		if ctx.Err() != nil {
			return
		}
		var first time.Duration
		if closed, ok := errors.AsType[*websocket.CloseError](err); ok {
			if why, fatal := fatalCloses[closed.Code]; fatal {
				b.link.Lost(fmt.Errorf("QQ closed the bot's connection: %s.", why))
				return
			}
			if time.Since(began) >= quickClose {
				quick = 0
			} else if quick++; quick >= quickCloses {
				b.link.Lost(errors.New("QQ keeps closing the bot's connection as soon as it opens. Check the bot's app id and secret, and " +
					"what the bot may do in QQ's portal."))
				return
			}
			switch code := closed.Code; {
			case code == 4004:
				b.token.Drop()
			case code == 4008:
				first = rateWait
			case forgotten(code):
				b.mu.Lock()
				b.session, b.sequence = "", 0
				b.mu.Unlock()
			}
		}
		for tries := 1; ; tries++ {
			wait := wire.Backoff(tries, time.Minute)
			switch {
			case tries == 1 && first > 0:
				wait = first
			case tries == 1 && (err == nil || time.Since(began) > time.Minute):
				wait = time.Second
			}
			if err != nil {
				b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to QQ fell")
			}
			if !wire.Sleep(ctx, wait) {
				return
			}
			if conn, err = b.dial(ctx); err == nil {
				break
			}
			if _, fatal := errors.AsType[*wire.Fatal](err); fatal {
				b.lost(err)
				return
			}
		}
	}
}

// One frame of the socket
type frame struct {
	Op       int             `json:"op"`
	Sequence *int64          `json:"s,omitempty"`
	Type     string          `json:"t,omitempty"`
	Data     json.RawMessage `json:"d,omitempty"`
}

// Reads one socket until it fails, nil when QQ asked for it to be opened anew. The bot says who it is once QQ greets it, going on from
// where the last socket left off when there was one, and then answers QQ's pulse
func (b *bot) serve(ctx context.Context, conn *websocket.Conn) error {
	var writing sync.Mutex
	write := func(op int, data any) error {
		writing.Lock()
		defer writing.Unlock()
		conn.SetWriteDeadline(time.Now().Add(callLimit))
		return conn.WriteJSON(map[string]any{"op": op, "d": data})
	}
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		<-serving.Done()
		// Closing the socket ends the read that waits on it
		conn.Close()
	}()
	for {
		var f frame
		if err := conn.ReadJSON(&f); err != nil {
			return err
		}
		if f.Sequence != nil {
			b.mu.Lock()
			b.sequence = max(b.sequence, *f.Sequence)
			b.mu.Unlock()
		}
		switch f.Op {
		case opHello:
			var hello struct {
				Interval int `json:"heartbeat_interval"`
			}
			json.Unmarshal(f.Data, &hello)
			token, err := b.token.Get(ctx)
			if err != nil {
				return err
			}
			b.mu.Lock()
			session, sequence := b.session, b.sequence
			b.mu.Unlock()
			if session != "" {
				err = write(opResume, map[string]any{"token": "QQBot " + token, "session_id": session, "seq": sequence})
			} else {
				err = write(opIdentify, map[string]any{"token": "QQBot " + token, "intents": intents, "shard": []int{0, 1},
					"properties": map[string]string{"$os": "linux", "$browser": "icebath", "$device": "icebath"}})
			}
			if err != nil {
				return err
			}
			every := time.Duration(max(hello.Interval, 5000)) * time.Millisecond * 4 / 5
			go func() {
				ticker := time.NewTicker(every)
				defer ticker.Stop()
				for {
					select {
					case <-serving.Done():
						return
					case <-ticker.C:
						b.mu.Lock()
						sequence := b.sequence
						b.mu.Unlock()
						write(opHeartbeat, sequence)
					}
				}
			}()
		case opReconnect:
			return nil
		case opInvalid:
			// A session QQ no longer knows can't be gone on from
			if string(f.Data) != "true" {
				b.mu.Lock()
				b.session, b.sequence = "", 0
				b.mu.Unlock()
			}
			return nil
		case opDispatch:
			b.dispatched(f)
		}
	}
}

// Someone who wrote, as QQ names them by where they wrote
type author struct {
	ID     string `json:"id"`
	User   string `json:"user_openid"`
	Member string `json:"member_openid"`
	Name   string `json:"username"`
	Bot    bool   `json:"bot"`
}

// A file a message carries, as QQ tells of it
type attachment struct {
	Type string `json:"content_type"`
	URL  string `json:"url"`
	Name string `json:"filename"`
	Size int64  `json:"size"`
	// What QQ heard in a voice message, and the same sound in a form any player takes
	Heard string `json:"asr_refer_text"`
	WAV   string `json:"voice_wav_url"`
}

// A message as QQ tells of it
type message struct {
	ID        string          `json:"id"`
	Content   string          `json:"content"`
	Timestamp json.RawMessage `json:"timestamp"`
	Group     string          `json:"group_openid"`
	Channel   string          `json:"channel_id"`
	Guild     string          `json:"guild_id"`
	Author    author          `json:"author"`
	Member    struct {
		Nick string `json:"nick"`
	} `json:"member"`
	Attachments []attachment `json:"attachments"`
	Reference   struct {
		ID string `json:"message_id"`
	} `json:"message_reference"`
	// What kind of message it is, quoting for one that answers another, and the parts of the message it quotes
	Kind     int `json:"message_type"`
	Elements []struct {
		Content     string       `json:"content"`
		Attachments []attachment `json:"attachments"`
	} `json:"msg_elements"`
}

// Kind of a message that quotes another
const quoting = 103

// The name that calls the bot in a message, as QQ writes it in a channel, and as it starts the message of a group
var (
	named   = regexp.MustCompile(`<@!?\w+>\s*`)
	leading = regexp.MustCompile(`^@\S+\s*`)
)

// Ends of the names of the files QQ carries voice messages in, when it says no kind of its own
var voiceEnds = []string{".silk", ".amr", ".mp3", ".wav", ".ogg", ".m4a", ".aac", ".speex", ".flac"}

// Hands what QQ told of to the host: a message as what the person wrote and sent, and a tapped choice as a press
func (b *bot) dispatched(f frame) {
	switch f.Type {
	case "READY":
		var ready struct {
			Session string `json:"session_id"`
			User    struct {
				ID   string `json:"id"`
				Name string `json:"username"`
			} `json:"user"`
		}
		json.Unmarshal(f.Data, &ready)
		b.mu.Lock()
		b.session, b.id, b.name = ready.Session, ready.User.ID, ready.User.Name
		b.mu.Unlock()
		return
	case "INTERACTION_CREATE":
		b.tapped(f.Data)
		return
	case "PUBLIC_MESSAGE_DELETE", "MESSAGE_DELETE", "DIRECT_MESSAGE_DELETE":
		b.deleted(f.Type, f.Data)
		return
	}
	var m message
	if json.Unmarshal(f.Data, &m) != nil || m.ID == "" || m.Author.Bot {
		return
	}
	var chat gateway.Chat
	from := gateway.Person{Name: strs.Filled(m.Member.Nick, m.Author.Name)}
	mentioned := true
	switch f.Type {
	case "C2C_MESSAGE_CREATE":
		chat, from.ID = gateway.Chat{ID: m.Author.User, Kind: gateway.Direct}, m.Author.User
	case "GROUP_AT_MESSAGE_CREATE":
		chat, from.ID = gateway.Chat{ID: m.Group + inGroup, Kind: gateway.Group}, m.Author.Member
	case "AT_MESSAGE_CREATE", "MESSAGE_CREATE", "GUILD_AT_MESSAGE_CREATE", "GUILD_MESSAGE_CREATE":
		chat, from.ID = gateway.Chat{ID: m.Channel + inChannel, Kind: gateway.Channel, Scope: m.Guild}, m.Author.ID
		mentioned = f.Type == "AT_MESSAGE_CREATE" || f.Type == "GUILD_AT_MESSAGE_CREATE"
	case "DIRECT_MESSAGE_CREATE":
		chat, from.ID = gateway.Chat{ID: m.Guild + inGuild, Kind: gateway.Direct}, m.Author.ID
	default:
		return
	}
	if strings.HasPrefix(chat.ID, "@") || from.ID == "" {
		return
	}
	b.mu.Lock()
	b.last[chat.ID] = m.ID
	b.mu.Unlock()
	out := gateway.Message{ID: m.ID, Chat: chat, From: from, Mentioned: mentioned, Text: strings.TrimSpace(m.Content),
		Time: written(m.Timestamp)}
	// The name that calls the bot is no part of what the person asks
	switch chat.Kind {
	case gateway.Group:
		out.Text = strings.TrimSpace(leading.ReplaceAllString(named.ReplaceAllString(out.Text, ""), ""))
	case gateway.Channel:
		out.Text = strings.TrimSpace(named.ReplaceAllString(out.Text, ""))
	}
	if m.Reference.ID != "" {
		out.Reply = &gateway.Quote{ID: m.Reference.ID}
	}
	var heard []string
	out.Files, heard = carried(m.Attachments, false)
	// What QQ heard in a voice message stands for the words of one that came without any
	if out.Text == "" {
		out.Text = strings.Join(heard, "\n")
	}
	// A message that quotes another carries what it quotes: its words and what QQ heard in its voice messages as the quote, and its
	// other files beside the message's own
	if m.Kind == quoting && len(m.Elements) > 0 {
		var said, quoted []string
		for _, element := range m.Elements {
			if text := strings.TrimSpace(element.Content); text != "" {
				said = append(said, text)
			}
			more, words := carried(element.Attachments, true)
			out.Files, quoted = append(out.Files, more...), append(quoted, words...)
		}
		if text := strings.TrimSpace(strings.Join(append([]string{strings.Join(said, " ")}, quoted...), "\n")); text != "" {
			if out.Reply == nil {
				out.Reply = &gateway.Quote{}
			}
			out.Reply.Text = text
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	b.link.Receive(out)
}

// The files of a message, and what QQ heard in its voice messages. A voice message of a message quoted is no recording of the person
// who writes, so it comes as the sound it is, and one QQ heard words in comes as those words alone
func carried(attachments []attachment, quoted bool) ([]gateway.File, []string) {
	var files []gateway.File
	var heard []string
	for _, one := range attachments {
		address := one.URL
		if strings.HasPrefix(address, "//") {
			address = "https:" + address
		}
		if address == "" {
			continue
		}
		kind := gateway.KindOf(one.Name)
		family, _, _ := strings.Cut(strings.ToLower(one.Type), "/")
		lower := strings.ToLower(one.Name)
		switch {
		case family == "image":
			kind = gateway.Image
		case family == "video":
			kind = gateway.Video
		case family == "audio" || family == "voice" || family != "file" &&
			slices.ContainsFunc(voiceEnds, func(end string) bool { return strings.HasSuffix(lower, end) }):
			kind = gateway.Voice
			// QQ keeps a voice message in a form few players take, and hands it out in one they all do beside it
			wav := one.WAV
			if strings.HasPrefix(wav, "//") {
				wav = "https:" + wav
			}
			address = strs.Filled(wav, address)
			words := strings.TrimSpace(one.Heard)
			if words != "" {
				heard = append(heard, words)
			}
			if quoted && words != "" {
				continue
			}
		}
		name := strs.Filled(one.Name, kind)
		if kind == gateway.Voice && one.WAV != "" {
			name = strings.TrimSuffix(name, filepath.Ext(name)) + ".wav"
		}
		if quoted && kind == gateway.Voice {
			kind = gateway.Audio
		}
		files = append(files, gateway.File{Kind: kind, Name: name, MIME: one.Type, Size: one.Size, URL: address, ID: address})
	}
	return files, heard
}

// When a message was written, as QQ tells it: a time in words or the milliseconds since 1970; zero when it tells neither
func written(raw json.RawMessage) time.Time {
	var text string
	if json.Unmarshal(raw, &text) != nil {
		text = string(raw)
	}
	text = strings.TrimSpace(text)
	if at, err := time.Parse(time.RFC3339, text); err == nil {
		return at
	}
	if milliseconds, err := strconv.ParseInt(text, 10, 64); err == nil && milliseconds > 0 {
		return time.UnixMilli(milliseconds)
	}
	return time.Time{}
}

// Hosts of QQ's own that keep the files of messages, which are asked for them with the bot's token
var stores = []string{"qq.com", "qq.com.cn", "qpic.cn"}

// Whether the address is of a host QQ keeps files on
func stored(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return slices.ContainsFunc(stores, func(domain string) bool { return host == domain || strings.HasSuffix(host, "."+domain) })
}

// Reads the bytes of a file a person sent: one QQ keeps is asked for with the bot's token, which QQ's stores of files may want, and one
// kept elsewhere is read as anyone reads it
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	if !stored(file.ID) {
		body, _, err := b.link.Open(ctx, gateway.File{URL: file.ID})
		return body, err
	}
	token, err := b.token.Get(ctx)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.ID, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "QQBot "+token)
	response, err := b.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, fmt.Errorf("QQ answered %s for the file.", response.Status)
	}
	return response.Body, nil
}

// What a chat is, as its id says: a group, a channel of a guild, or a chat with one person
func (b *bot) Describe(_ context.Context, id string) (gateway.Chat, error) {
	switch {
	case strings.HasSuffix(id, inGroup):
		return gateway.Chat{ID: id, Kind: gateway.Group}, nil
	case strings.HasSuffix(id, inChannel):
		return gateway.Chat{ID: id, Kind: gateway.Channel}, nil
	}
	return gateway.Chat{ID: id, Kind: gateway.Direct}, nil
}

// Tells the host that a message of a channel, or of a chat with one person within a guild, was taken back. QQ tells of none taken
// back in a group or in a chat with one person outside a guild
func (b *bot) deleted(kind string, data json.RawMessage) {
	var gone struct {
		Message message `json:"message"`
	}
	if json.Unmarshal(data, &gone) != nil || gone.Message.ID == "" {
		return
	}
	m := gone.Message
	chat := gateway.Chat{ID: m.Channel + inChannel, Kind: gateway.Channel, Scope: m.Guild}
	if kind == "DIRECT_MESSAGE_DELETE" {
		chat = gateway.Chat{ID: m.Guild + inGuild, Kind: gateway.Direct}
	}
	if strings.HasPrefix(chat.ID, "@") {
		return
	}
	b.link.Receive(gateway.Message{ID: m.ID, Chat: chat, Withdrawn: true})
}

// Hands a tapped choice to the host, and tells QQ the tap arrived
func (b *bot) tapped(data json.RawMessage) {
	var tap struct {
		ID      string `json:"id"`
		Group   string `json:"group_openid"`
		Member  string `json:"group_member_openid"`
		User    string `json:"user_openid"`
		Channel string `json:"channel_id"`
		Guild   string `json:"guild_id"`
		Data    struct {
			Resolved struct {
				Data    string `json:"button_data"`
				Button  string `json:"button_id"`
				User    string `json:"user_id"`
				Message string `json:"message_id"`
			} `json:"resolved"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &tap) != nil || tap.ID == "" {
		return
	}
	chat := gateway.Chat{ID: tap.User, Kind: gateway.Direct}
	switch {
	case tap.Group != "":
		chat = gateway.Chat{ID: tap.Group + inGroup, Kind: gateway.Group}
	case tap.Channel != "":
		chat = gateway.Chat{ID: tap.Channel + inChannel, Kind: gateway.Channel, Scope: tap.Guild}
	}
	from := gateway.Person{ID: strs.Filled(tap.Member, tap.User, tap.Data.Resolved.User)}
	if chat.ID == "" || from.ID == "" || tap.Data.Resolved.Data == "" {
		return
	}
	// QQ shows a choice as having failed unless it is told at once that the tap arrived
	go func() {
		ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
		defer cancel()
		if err := b.call(ctx, http.MethodPut, "/interactions/"+url.PathEscape(tap.ID), map[string]int{"code": 0}, nil); err != nil {
			b.link.Log().Debug().Err(err).Msg("QQ could not be told that a tap arrived")
		}
	}()
	b.link.Receive(gateway.Message{ID: tap.ID, Chat: chat, From: from,
		Press: &gateway.Press{Data: tap.Data.Resolved.Data, Message: tap.Data.Resolved.Message}})
}
