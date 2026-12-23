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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	qqbotconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/qqbot/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit caps characters per QQ message, and longer replies are split by the host.
const messageLimit = 4000

// callLimit is the HTTP request timeout for QQ API calls.
const callLimit = 30 * time.Second

// Gateway intents: C2C/group messages, guild messages, direct messages, and interactions.
const intents = 1<<25 | 1<<30 | 1<<12 | 1<<26

// QQ WebSocket opcode constants.
const (
	opDispatch  = 0
	opHeartbeat = 1
	opIdentify  = 2
	opResume    = 6
	opReconnect = 7
	opInvalid   = 9
	opHello     = 10
)

// Chat ID suffixes distinguishing groups, guild channels, and guild DMs.
const (
	inGroup   = "@group"
	inChannel = "@channel"
	inGuild   = "@dm"
)

// QR bind polling timeouts, retry limits, and bind status codes.
const (
	bindLimit = 8 * time.Minute
	bindPause = 2 * time.Second
	mostCodes = 3
	bindDone  = 2
	bindOver  = 3
)

// Rapid-close detection and rate-limit reconnect delay constants.
const (
	quickClose  = 5 * time.Second
	quickCloses = 3
	rateWait    = time.Minute
)

// fatalClose returns why a WebSocket close code is non-retryable, with true. Any other code gets false.
func fatalClose(code int) (string, bool) {
	switch code {
	case 4001:
		return "the bot sent an unrecognized frame type", true
	case 4002:
		return "the bot sent an invalid frame that QQ could not parse", true
	case 4010:
		return "the bot specified an unknown shard", true
	case 4011:
		return "the bot is in too many guilds for one connection", true
	case 4012:
		return "the bot uses a QQ API version that QQ no longer supports", true
	case 4013, 4014:
		return "the bot requested events without the required intent permissions", true
	case 4914:
		return "the bot is not published and may only be used in the sandbox", true
	case 4915:
		return "the bot is banned", true
	}
	return "", false
}

// forgotten reports whether close code requires a fresh Identify instead of Resume.
func forgotten(code int) bool {
	return code == 4006 || code == 4007 || code >= 4900 && code < 4914
}

const hint = "You are on QQ. Keep replies short and conversational. Markdown renders when enabled on the bot, and otherwise replies are sent as " +
	"plain text. To send a file, put MEDIA:/absolute/path on its own line (images, videos, and voice notes render inline, and other files " +
	"arrive as documents)."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    qqbotconfig.Name,
		Title:   "QQ",
		About:   "Your QQ bot",
		Limit:   messageLimit,
		Render:  func(markdown string) string { return markup.Render(markdown, markup.Tableless) },
		Buttons: true,
		// QQ displays up to 5 button rows per message.
		MostButtons: mostButtons,
		Hint:        hint,
		Access:      qqbotconfig.Shape,
		// Interactive buttons require Markdown permission. Fall back to text options otherwise.
		ChoicesOf: func(cfg *config.Config) (bool, int, bool) {
			return cfg.GetBool(qqbotconfig.Markdown), mostButtons, false
		},
		// Ready always returns true because credentials can be created via QR bind.
		Ready:   func(*config.Config) bool { return true },
		Connect: connect,
	})
}

// credentials stores persisted QQ bot app credentials.
type credentials struct {
	App    string `json:"app_id"`
	Secret string `json:"client_secret"`
}

// bot manages a QQ bot WebSocket and REST connection.
type bot struct {
	link                  *gateway.Link
	api, tokenURL, portal string
	client                *http.Client
	token                 *wire.Token
	// Disabled if QQ rejects Markdown messages.
	markdown bool

	mu sync.Mutex
	credentials
	// Bot identity and WebSocket resume state.
	id, name, session string
	sequence          int64
	// Per-chat latest message ID, typing throttle timestamps, and outbound msg_seq counter.
	last    map[string]string
	typed   map[string]time.Time
	counter int
	stop    context.CancelFunc
	ready   chan struct{}
	done    chan struct{}
}

// Ready returns a channel closed when linking ends, after Lost on failure.
func (b *bot) Ready() <-chan struct{} {
	return b.ready
}

// connect loads or provisions QQ bot credentials and opens the gateway WebSocket.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, api: strings.TrimRight(cfg.GetString(qqbotconfig.APIURL), "/"),
		tokenURL: cfg.GetString(qqbotconfig.TokenURL),
		portal:   strings.TrimRight(cfg.GetString(qqbotconfig.PortalURL), "/"),
		client:   link.Client(0), markdown: cfg.GetBool(qqbotconfig.Markdown), last: map[string]string{}, typed: map[string]time.Time{},
		counter: int(time.Now().UnixMilli() % sequences), ready: make(chan struct{}), done: make(chan struct{})}
	if cfg.GetBool(qqbotconfig.Sandbox) {
		b.api = strings.TrimRight(cfg.GetString(qqbotconfig.SandboxURL), "/")
	}
	b.App, b.Secret = strings.TrimSpace(cfg.GetString(qqbotconfig.AppID)), strings.TrimSpace(cfg.GetString(qqbotconfig.ClientSecret))
	if (b.App == "") != (b.Secret == "") {
		if b.App == "" {
			return nil, gateway.Stop(errors.New("QQ App ID is missing. Fill in App ID in QQ settings, or clear Client secret to create a bot by QR scan."))
		}
		return nil, gateway.Stop(errors.New("QQ Client secret is missing. Fill in Client secret in QQ settings, or clear App ID to create a bot by QR scan."))
	}
	if b.App == "" && b.Secret == "" {
		if data, err := os.ReadFile(b.kept()); err == nil {
			json.Unmarshal(data, &b.credentials)
			b.App, b.Secret = strings.TrimSpace(b.App), strings.TrimSpace(b.Secret)
			if (b.App == "") != (b.Secret == "") {
				b.App, b.Secret = "", ""
			}
		}
	}
	b.token = &wire.Token{Fetch: b.signIn}
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	if b.App == "" && b.Secret == "" {
		task, key, err := b.bind(ctx)
		if err != nil {
			stop()
			return nil, err
		}
		go func() {
			defer close(b.done)
			if !b.await(running, task, key) {
				close(b.ready)
				return
			}
			conn, err := b.dial(running)
			if err != nil {
				b.lost(err)
				close(b.ready)
				return
			}
			close(b.ready)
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
	close(b.ready)
	go func() {
		defer close(b.done)
		b.listen(running, conn)
	}()
	return b, nil
}

// kept returns the path to persisted bot.json.
func (b *bot) kept() string {
	return filepath.Join(b.link.Folder(), "bot.json")
}

// lost reports a fatal connection failure to the host.
func (b *bot) lost(err error) {
	if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
		err = fatal.Err
	}
	b.link.Lost(err)
}

// portalAnswer represents a QQ bot-provisioning portal response.
type portalAnswer struct {
	Code    int    `json:"retcode"`
	Message string `json:"msg"`
	Data    struct {
		Task   string `json:"task_id"`
		Status int    `json:"status"`
		App    string `json:"bot_appid"`
		Secret string `json:"bot_encrypt_secret"`
		// OpenID of the user who scanned the QR code.
		User string `json:"user_openid"`
	} `json:"data"`
}

// portalCall sends a POST request to the QQ provisioning portal.
func (b *bot) portalCall(ctx context.Context, path string, body any) (portalAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var answer portalAnswer
	if err := wire.JSON(ctx, b.client, http.MethodPost, b.portal+path, http.Header{"User-Agent": {"icebath"}}, body, &answer); err != nil {
		return answer, err
	}
	if answer.Code != 0 {
		return answer, fmt.Errorf("QQ returned error %d: %s", answer.Code, strs.Filled(answer.Message, "no reason given"))
	}
	return answer, nil
}

// bind creates a QR provisioning task and prompts the user to scan it.
func (b *bot) bind(ctx context.Context) (string, string, error) {
	raw := make([]byte, 32)
	rand.Read(raw)
	key := base64.StdEncoding.EncodeToString(raw)
	answer, err := b.portalCall(ctx, "/lite/create_bind_task", map[string]string{"key": key})
	if err != nil {
		return "", "", fmt.Errorf("Failed to request QQ bot creation QR code: %w", err)
	}
	if answer.Data.Task == "" {
		return "", "", errors.New("QQ returned an empty bot creation task ID.")
	}
	b.link.Tell("To create a QQ bot, open this URL and scan the QR code with QQ on your phone: " + b.portal +
		"/qqbot/openclaw/connect.html?task_id=" + url.QueryEscape(answer.Data.Task) + "&_wv=2&source=icebath")
	return answer.Data.Task, key, nil
}

// await polls for QR bind completion and saves provisioned credentials.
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
				return give(errors.New("QQ bot QR code expired repeatedly without being scanned. Retry to generate a new code."))
			}
			if task, key, err = b.bind(ctx); err != nil {
				return give(err)
			}
		case answer.Data.Status == bindDone:
			secret, err := opened(answer.Data.Secret, key)
			if err != nil || answer.Data.App == "" {
				return give(errors.New("Failed to decrypt QQ bot secret. Retry to generate a new code."))
			}
			b.mu.Lock()
			b.credentials = credentials{App: answer.Data.App, Secret: secret}
			data, _ := json.MarshalIndent(b.credentials, "", "  ")
			b.mu.Unlock()
			if err := fsx.Write(b.kept(), data, 0o600); err != nil {
				b.link.Log().Warn().Err(err).Msg("Failed to save QQ bot credentials")
			}
			b.link.Tell("")
			// Log owner OpenID for allowlist configuration.
			b.link.Log().Info().Str("app", answer.Data.App).Str("owner", answer.Data.User).Msg("QQ bot created")
			return true
		}
		if !wire.Sleep(ctx, bindPause) {
			return false
		}
	}
	if ctx.Err() == nil {
		give(errors.New("QQ bot QR code was not scanned in time. Retry to generate a new code."))
	}
	return false
}

// opened decrypts the AES-GCM-encrypted bot client secret.
func opened(sealed, key string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	secret, failed := base64.StdEncoding.DecodeString(key)
	if err != nil || failed != nil || len(raw) < 12+16 {
		return "", errors.New("invalid encrypted secret format")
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
		return "", errors.New("failed to decrypt secret with task key")
	}
	return string(plain), nil
}

// signIn fetches an access token from QQ's token endpoint.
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
		return "", 0, &wire.Fatal{Err: fmt.Errorf("QQ rejected bot credentials (%s). Check App ID and Client secret in /settings qq.",
			strs.Filled(granted.Message, "no reason given"))}
	}
	seconds, _ := granted.Seconds.Int64()
	return granted.Token, time.Duration(max(seconds, 60)) * time.Second, nil
}

// refusal represents a QQ API error response.
type refusal struct {
	Status int
	// Top-level and business-specific QQ error codes.
	Code    int    `json:"code"`
	Biz     int    `json:"err_code"`
	Message string `json:"message"`
}

func (r *refusal) Error() string {
	return fmt.Sprintf("QQ error %d: %s", r.code(), strs.Filled(r.Message, http.StatusText(r.Status)))
}

// code returns the business error code when non-zero, otherwise Code.
func (r *refusal) code() int {
	if r.Biz != 0 {
		return r.Biz
	}
	return r.Code
}

// call sends an authenticated QQ API request, refreshing the token once on 401.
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

// dial fetches the QQ gateway WebSocket URL and opens a connection.
func (b *bot) dial(ctx context.Context) (*websocket.Conn, error) {
	var where struct {
		URL string `json:"url"`
	}
	if err := b.call(ctx, http.MethodGet, "/gateway", nil, &where); err != nil {
		if _, fatal := errors.AsType[*wire.Fatal](err); fatal {
			return nil, err
		}
		return nil, fmt.Errorf("Failed to get QQ gateway URL: %w", err)
	}
	if where.URL == "" {
		return nil, errors.New("QQ returned an empty gateway URL.")
	}
	conn, err := wire.Dial(ctx, b.link.Env(), where.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("Failed to connect to QQ gateway: %w", err)
	}
	return conn, nil
}

// listen runs the WebSocket read loop and handles reconnects, close codes, and fatal errors.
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
			if why, fatal := fatalClose(closed.Code); fatal {
				b.link.Lost(fmt.Errorf("QQ closed the bot connection: %s.", why))
				return
			}
			if time.Since(began) >= quickClose {
				quick = 0
			} else if quick++; quick >= quickCloses {
				b.link.Lost(errors.New("QQ repeatedly closed the connection immediately. Check App ID, Client secret, and bot " +
					"permissions in QQ's portal."))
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
				b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("QQ gateway connection dropped")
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

// frame represents a QQ gateway WebSocket payload.
type frame struct {
	Op       int             `json:"op"`
	Sequence *int64          `json:"s,omitempty"`
	Type     string          `json:"t,omitempty"`
	Data     json.RawMessage `json:"d,omitempty"`
}

// serve handles one WebSocket session until error or server-requested reconnect.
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
	// Closed to stop the prior heartbeat goroutine when the server sends a new hello. Also terminates when serving ends.
	var beat chan struct{}
	go func() {
		<-serving.Done()
		// Unblock ReadJSON when context is canceled.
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
			if beat != nil {
				close(beat)
			}
			beat = make(chan struct{})
			every := time.Duration(max(hello.Interval, 5000)) * time.Millisecond * 4 / 5
			go func(replaced <-chan struct{}) {
				ticker := time.NewTicker(every)
				defer ticker.Stop()
				for {
					select {
					case <-replaced:
						return
					case <-serving.Done():
						return
					case <-ticker.C:
						b.mu.Lock()
						sequence := b.sequence
						b.mu.Unlock()
						write(opHeartbeat, sequence)
					}
				}
			}(beat)
		case opReconnect:
			return nil
		case opInvalid:
			// Clear resume state when session is invalid and non-resumable.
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

// author identifies a message sender across C2C, group, and guild contexts.
type author struct {
	ID     string `json:"id"`
	User   string `json:"user_openid"`
	Member string `json:"member_openid"`
	Name   string `json:"username"`
	Bot    bool   `json:"bot"`
}

// attachment represents a QQ message attachment.
type attachment struct {
	Type string `json:"content_type"`
	URL  string `json:"url"`
	Name string `json:"filename"`
	Size int64  `json:"size"`
	// ASR transcript and standard WAV URL for voice attachments.
	Heard string `json:"asr_refer_text"`
	WAV   string `json:"voice_wav_url"`
}

// message represents a QQ inbound message payload.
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
	// Message type and quoted message elements.
	Kind     int `json:"message_type"`
	Elements []struct {
		Content     string       `json:"content"`
		Attachments []attachment `json:"attachments"`
	} `json:"msg_elements"`
}

// quoting is QQ's message_type for quoted replies.
const quoting = 103

// Mention prefixes stripped from inbound channel and group messages.
var (
	named   = lazyRegexp(`<@!?\w+>\s*`)
	leading = lazyRegexp(`^@\S+\s*`)
)

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// voiceEnds lists audio file extensions treated as voice notes.
var voiceEnds = []string{".silk", ".amr", ".mp3", ".wav", ".ogg", ".m4a", ".aac", ".speex", ".flac"}

// dispatched processes inbound QQ gateway dispatch events.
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
	// Strip bot mention prefixes from group and channel text.
	switch chat.Kind {
	case gateway.Group:
		out.Text = strings.TrimSpace(leading().ReplaceAllString(named().ReplaceAllString(out.Text, ""), ""))
	case gateway.Channel:
		out.Text = strings.TrimSpace(named().ReplaceAllString(out.Text, ""))
	}
	if m.Reference.ID != "" {
		out.Reply = &gateway.Quote{ID: m.Reference.ID}
	}
	var heard []string
	out.Files, heard = carried(m.Attachments, false)
	// Use voice ASR transcript when text is empty.
	if out.Text == "" {
		out.Text = strings.Join(heard, "\n")
	}
	// Populate Quote from msg_elements on quoted replies.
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

// carried converts QQ attachments into gateway files and ASR transcripts.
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
			// Prefer QQ's transcoded WAV URL for voice messages when available.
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

// written parses an RFC3339 timestamp or millisecond epoch value.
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

// QQ media host domains that require bot token authentication when downloading user attachments.
var stores = []string{"qq.com", "qq.com.cn", "qpic.cn"}

// stored reports whether address points to an authenticated QQ media host.
func stored(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	return slices.ContainsFunc(stores, func(domain string) bool { return host == domain || strings.HasSuffix(host, "."+domain) })
}

// Fetch downloads an incoming attachment, sending the bot token to QQ media hosts and fetching external URLs anonymously.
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
		return nil, fmt.Errorf("QQ returned %s while downloading the file.", response.Status)
	}
	return response.Body, nil
}

// Describe parses a QQ chat ID suffix into its corresponding gateway.Chat kind.
func (b *bot) Describe(_ context.Context, id string) (gateway.Chat, error) {
	switch {
	case strings.HasSuffix(id, inGroup):
		return gateway.Chat{ID: id, Kind: gateway.Group}, nil
	case strings.HasSuffix(id, inChannel):
		return gateway.Chat{ID: id, Kind: gateway.Channel}, nil
	}
	return gateway.Chat{ID: id, Kind: gateway.Direct}, nil
}

// deleted forwards channel and guild-DM message deletion events to the gateway (QQ does not emit deletion events for group or C2C DMs).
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

// tapped forwards an interactive button press to the gateway and acknowledges the interaction to QQ.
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
	// Acknowledge the interaction immediately so QQ does not display a button failure.
	go func() {
		ctx, cancel := context.WithTimeout(b.link.Context(), callLimit)
		defer cancel()
		if err := b.call(ctx, http.MethodPut, "/interactions/"+url.PathEscape(tap.ID), map[string]int{"code": 0}, nil); err != nil {
			b.link.Log().Debug().Err(err).Msg("Failed to acknowledge button press to QQ")
		}
	}()
	b.link.Receive(gateway.Message{ID: tap.ID, Chat: chat, From: from,
		Press: &gateway.Press{Data: tap.Data.Resolved.Data, Message: tap.Data.Resolved.Message}})
}
