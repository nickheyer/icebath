package gateway

import (
	"context"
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
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	wecomconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Message limits: 4,000 characters for WebSocket bots and 2,000 bytes for REST callback apps (below WeCom's 2,048-byte cap).
const (
	messageLimit = 4000
	appLimit     = 2000
)

// WebSocket request timeout, heartbeat interval, and max tracked request IDs.
const (
	answerLimit = 15 * time.Second
	pingEvery   = 30 * time.Second
	mostKnown   = 1000
)

// WeCom WebSocket command names.
const (
	subscribe = "aibot_subscribe"
	callback  = "aibot_msg_callback"
	oldStyle  = "aibot_callback"
	happened  = "aibot_event_callback"
	respond   = "aibot_respond_msg"
	push      = "aibot_send_msg"
	ping      = "ping"
)

// expired lists WeCom error codes indicating a stream response window has closed.
var expired = []int{846608, 846604}

// unsubscribed indicates the WebSocket session was dropped by WeCom.
const unsubscribed = 846609

// WeCom QR bot-provisioning endpoints and polling timing.
const (
	makeAddress = "https://work.weixin.qq.com/ai/qc/generate"
	madeAddress = "https://work.weixin.qq.com/ai/qc/query_result"
	scanAddress = "https://work.weixin.qq.com/ai/qc/gen"
	scanPause   = 3 * time.Second
	scanLimit   = 5 * time.Minute
)

// Debounce timeout for attachment-first pairs and character threshold for split long messages.
const (
	fileWait = 800 * time.Millisecond
	cutAt    = 3900
)

const hint = "You are in WeCom. Markdown is supported: headings, bold, links, quotes, inline code, and code blocks; tables render as " +
	"plain text blocks. Keep replies concise. To send a file, put MEDIA:/absolute/path on its own line: images and videos up to 10 MB " +
	"display inline, other files up to 20 MB send as documents, and only AMR audio files send as voice messages."

const callbackHint = "You are in a WeCom app in plain text: avoid Markdown, because its syntax will appear literally. Keep replies concise. " +
	"To send a file, put MEDIA:/absolute/path on its own line: images up to 10 MB and MP4 videos display inline, other files up to 20 MB " +
	"send as documents, and only AMR audio files send as voice messages."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         wecomconfig.Name,
		Title:        "WeCom",
		About:        "Your WeCom bot",
		VoiceFormat:  "amr",
		VoiceLongest: time.Minute,
		Limit:        messageLimit,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Tableless) },
		Hint:         hint,
		Access:       wecomconfig.Shape,
		// Auto-provisioning creates a bot via QR scan when credentials are omitted.
		Ready:   func(*config.Config) bool { return true },
		Connect: connect,
	})
	registry.Register(gateway.Platform{
		Name:         wecomconfig.CallbackName,
		Title:        "WeCom app",
		About:        "Your organisation's WeCom apps",
		VoiceFormat:  "amr",
		VoiceLongest: time.Minute,
		Limit:        appLimit,
		Measure:      markup.Bytes,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Buttons:      true,
		LongestLabel: labelLimit,
		Hint:         callbackHint,
		Access:       wecomconfig.CallbackShape,
		Ready:        func(cfg *config.Config) bool { return len(declared(cfg)) > 0 },
		Connect:      connectApp,
	})
}

// frame represents a WeCom WebSocket protocol envelope.
type frame struct {
	Command string `json:"cmd,omitempty"`
	Headers struct {
		Request string `json:"req_id"`
	} `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	Code    int             `json:"errcode"`
	Message string          `json:"errmsg"`
}

// stream tracks an active streaming reply attached to an incoming request ID.
type stream struct {
	request, id, content string
	began                time.Time
	frames               int
	timer                *time.Timer
}

// made stores QR-provisioned bot credentials persisted on disk.
type made struct {
	ID     string `json:"bot_id"`
	Secret string `json:"secret"`
}

// bot manages a profile's WeCom WebSocket bot connection.
type bot struct {
	link               *gateway.Link
	client             *http.Client
	address            string
	device             string
	textWait, longWait time.Duration

	conn    *websocket.Conn
	writing sync.Mutex
	// Serialize reading and rewriting held.json across timers and Close.
	keeping sync.Mutex

	mu         sync.Mutex
	id, secret string
	made       bool
	// Pending WebSocket command responses keyed by req_id.
	pending map[string]chan frame
	// Incoming req_id values keyed by message ID and last req_id per chat.
	requests map[string]string
	order    []string
	last     map[string]string
	// Request IDs that already consumed their single allowed streaming reply.
	used map[string]bool
	// Active streaming replies keyed by stream ID.
	streams map[string]*stream
	// Streams opened empty by Typing, keyed by the request ID they answer, which the request's first growing send adopts.
	seeded map[string]string
	// Multi-part messages awaiting debounce flush, keyed by chat and sender and numbered in arrival order.
	gathering  map[string]*gathered
	arrivals   int64
	closed     bool
	stop       context.CancelFunc
	delivering sync.WaitGroup
	ready      chan struct{}
	done       chan struct{}
}

// Ready returns a channel closed when linking ends, after Lost on failure.
func (b *bot) Ready() <-chan struct{} {
	return b.ready
}

// connect initializes the WeCom WebSocket bot, provisioning credentials via QR scan if unconfigured.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, client: link.Client(0), device: "icebath-" + strs.Random(12), pending: map[string]chan frame{},
		requests: map[string]string{}, last: map[string]string{}, used: map[string]bool{}, streams: map[string]*stream{},
		seeded: map[string]string{}, gathering: map[string]*gathered{}, ready: make(chan struct{}), done: make(chan struct{})}
	b.address = strings.TrimSpace(cfg.GetString(wecomconfig.SocketURL))
	b.textWait, b.longWait = cfg.GetDuration(wecomconfig.TextWait), cfg.GetDuration(wecomconfig.LongTextWait)
	b.id, b.secret = strings.TrimSpace(cfg.GetString(wecomconfig.BotID)), strings.TrimSpace(cfg.GetString(wecomconfig.Secret))
	if (b.id == "") != (b.secret == "") {
		if b.id == "" {
			return nil, gateway.Stop(errors.New("WeCom Bot ID is missing. Fill in Bot ID in WeCom settings, or clear Secret to create a bot by QR scan."))
		}
		return nil, gateway.Stop(errors.New("WeCom Secret is missing. Fill in Secret in WeCom settings, or clear Bot ID to create a bot by QR scan."))
	}
	if b.id == "" && b.secret == "" {
		var kept made
		b.made = true
		if data, err := os.ReadFile(b.kept()); err == nil && json.Unmarshal(data, &kept) == nil {
			id, secret := strings.TrimSpace(kept.ID), strings.TrimSpace(kept.Secret)
			if id != "" && secret != "" {
				b.id, b.secret = id, secret
			}
		}
	}
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	if b.id == "" && b.secret == "" {
		code, err := b.code(ctx)
		if err != nil {
			stop()
			return nil, err
		}
		go func() {
			defer close(b.done)
			if !b.await(running, code) {
				close(b.ready)
				return
			}
			conn, err := b.dial(running)
			if err != nil {
				if running.Err() == nil {
					b.link.Lost(b.refused(err))
				}
				close(b.ready)
				return
			}
			close(b.ready)
			b.admitted(running, conn)
		}()
		return b, nil
	}
	conn, err := b.dial(ctx)
	if err != nil {
		stop()
		return nil, b.refused(err)
	}
	close(b.ready)
	go func() {
		defer close(b.done)
		b.admitted(running, conn)
	}()
	return b, nil
}

// kept returns the path to the persisted auto-provisioned bot credentials file.
func (b *bot) kept() string {
	return filepath.Join(b.link.Folder(), "bot.json")
}

// refused clears stored auto-provisioned credentials if WeCom permanently rejected them.
func (b *bot) refused(err error) error {
	fatal, ok := errors.AsType[*wire.Fatal](err)
	if !ok {
		return err
	}
	if b.made {
		os.Remove(b.kept())
		return errors.New("WeCom rejected the stored bot credentials; a new bot will be created on the next attempt.")
	}
	return fatal.Err
}

// code requests a QR provisioning code from WeCom and surfaces the scan URL to the user.
func (b *bot) code(ctx context.Context) (string, error) {
	var asked struct {
		Data struct {
			Code string `json:"scode"`
			Auth string `json:"auth_url"`
		} `json:"data"`
	}
	asking, cancel := context.WithTimeout(ctx, answerLimit)
	defer cancel()
	if err := wire.JSON(asking, b.client, http.MethodGet, makeAddress+"?source=icebath", nil, nil, &asked); err != nil {
		return "", fmt.Errorf("Failed to request WeCom bot creation QR code: %w", err)
	}
	code := strings.TrimSpace(asked.Data.Code)
	if code == "" || strings.TrimSpace(asked.Data.Auth) == "" {
		return "", errors.New("WeCom did not return a QR code for bot creation.")
	}
	b.link.Tell("To create a WeCom bot, open this URL and scan the QR code with WeCom on your phone: " + scanAddress + "?" +
		url.Values{"source": {"icebath"}, "scode": {code}}.Encode())
	return code, nil
}

// await polls WeCom until the QR code is scanned or scanLimit expires, saving the resulting bot credentials.
func (b *bot) await(ctx context.Context, code string) bool {
	for deadline := time.Now().Add(scanLimit); time.Now().Before(deadline); {
		if !wire.Sleep(ctx, scanPause) {
			return false
		}
		var result struct {
			Data struct {
				Status string `json:"status"`
				Bot    struct {
					ID     string `json:"botid"`
					Named  string `json:"bot_id"`
					Secret string `json:"secret"`
				} `json:"bot_info"`
			} `json:"data"`
		}
		asking, cancel := context.WithTimeout(ctx, answerLimit)
		err := wire.JSON(asking, b.client, http.MethodGet, madeAddress+"?"+url.Values{"scode": {code}}.Encode(), nil, nil, &result)
		cancel()
		// Retry transient errors and pending scan statuses until timeout.
		if err != nil || !strings.EqualFold(strings.TrimSpace(result.Data.Status), "success") {
			continue
		}
		b.link.Tell("")
		shown := result.Data.Bot
		id, secret := strs.Filled(strings.TrimSpace(shown.ID), strings.TrimSpace(shown.Named)), strings.TrimSpace(shown.Secret)
		if id == "" || secret == "" {
			b.link.Lost(errors.New("WeCom reported the QR code was scanned without returning bot credentials. A new code will be generated on the next attempt."))
			return false
		}
		data, _ := json.MarshalIndent(made{ID: id, Secret: secret}, "", "  ")
		if err := fsx.Write(b.kept(), data, 0o600); err != nil {
			b.link.Log().Warn().Err(err).Msg("Failed to save WeCom bot credentials; a new bot will be created next time")
		}
		b.mu.Lock()
		b.id, b.secret = id, secret
		b.mu.Unlock()
		b.link.Log().Info().Str("bot", id).Msg("Created WeCom bot")
		return true
	}
	if ctx.Err() == nil {
		b.link.Tell("")
		b.link.Lost(errors.New("WeCom QR code scan timed out. A new code will be generated on the next attempt."))
	}
	return false
}

// dial connects to the WeCom WebSocket endpoint and authenticates via aibot_subscribe.
func (b *bot) dial(ctx context.Context) (*websocket.Conn, error) {
	b.mu.Lock()
	id, secret := b.id, b.secret
	b.mu.Unlock()
	conn, err := wire.Dial(ctx, b.link.Env(), b.address, nil)
	if err != nil {
		return nil, fmt.Errorf("Failed to reach WeCom: %w", err)
	}
	request := subscribe + "-" + strs.Random(16)
	body, _ := json.Marshal(map[string]string{"bot_id": id, "secret": secret, "device_id": b.device})
	hello := frame{Command: subscribe, Body: body}
	hello.Headers.Request = request
	conn.SetWriteDeadline(time.Now().Add(answerLimit))
	if err := conn.WriteJSON(hello); err != nil {
		conn.Close()
		return nil, fmt.Errorf("Failed to reach WeCom: %w", err)
	}
	// Ignore unrelated frames arriving before the subscribe acknowledgment.
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		answer, ok, err := b.next(conn)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("WeCom failed to respond to bot login: %w", err)
		}
		if !ok || answer.Headers.Request != request || answer.Command == ping {
			continue
		}
		if answer.Code != 0 {
			conn.Close()
			return nil, &wire.Fatal{Err: fmt.Errorf("WeCom rejected the bot ID and secret: %s. Check them in /settings wecom.",
				strs.Filled(answer.Message, "no reason given"))}
		}
		conn.SetReadDeadline(time.Time{})
		return conn, nil
	}
}

// admitted hands the gateway the messages an earlier connection held once it has admitted this one, and then listens. Held messages
// arrived before anything this connection reads, so listening starts only behind them, and a connection the gateway closes without
// admitting it hands over nothing, leaves them held, and closes the socket it never listened on.
func (b *bot) admitted(ctx context.Context, conn *websocket.Conn) {
	select {
	case <-b.link.Admitted():
		b.redispatch()
	case <-ctx.Done():
		conn.Close()
		return
	}
	b.listen(ctx, conn)
}

// listen maintains the WebSocket loop, reconnecting with backoff until ctx cancels or a fatal error occurs.
func (b *bot) listen(ctx context.Context, conn *websocket.Conn) {
	opened := conn
	err := wire.Keep(ctx, func(ctx context.Context) (*websocket.Conn, error) {
		if opened != nil {
			first := opened
			opened = nil
			return first, nil
		}
		fresh, err := b.dial(ctx)
		if _, ok := errors.AsType[*wire.Fatal](err); ok {
			return nil, &wire.Fatal{Err: b.refused(err)}
		}
		return fresh, err
	}, func(ctx context.Context, conn *websocket.Conn) error {
		defer b.unseedAll()
		defer b.fail(errors.New("WeCom WebSocket connection closed"))
		return b.serve(ctx, conn)
	}, func(err error, wait time.Duration) {
		b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("WeCom WebSocket disconnected")
	})
	if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
		b.link.Lost(fatal.Err)
	}
}

// fail rejects all in-flight WebSocket requests when the socket closes.
func (b *bot) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, waiting := range b.pending {
		answer := frame{Code: -1, Message: err.Error()}
		select {
		case waiting <- answer:
		default:
		}
		delete(b.pending, id)
	}
}

// next reads and parses one JSON WebSocket frame, escaping raw control characters that WeCom occasionally emits.
func (b *bot) next(conn *websocket.Conn) (frame, bool, error) {
	_, data, err := conn.ReadMessage()
	if err != nil {
		return frame{}, false, err
	}
	var f frame
	if json.Unmarshal(data, &f) == nil || json.Unmarshal(escaped(data), &f) == nil {
		return f, true, nil
	}
	b.link.Log().Warn().Int("size", len(data)).Msg("Skipping non-JSON WeCom frame")
	return frame{}, false, nil
}

// escaped replaces invalid UTF-8 bytes and escapes raw control characters inside JSON string literals.
func escaped(data []byte) []byte {
	var out strings.Builder
	inside, escaping := false, false
	for _, r := range strings.ToValidUTF8(string(data), string(utf8.RuneError)) {
		switch {
		case escaping:
			escaping = false
		case inside && r == '\\':
			escaping = true
		case r == '"':
			inside = !inside
		case inside && r < 0x20:
			fmt.Fprintf(&out, `\u%04x`, r)
			continue
		}
		out.WriteRune(r)
	}
	return []byte(out.String())
}

// serve runs the WebSocket read loop and heartbeat ticker until an error occurs or ctx is canceled.
func (b *bot) serve(ctx context.Context, conn *websocket.Conn) error {
	b.writing.Lock()
	b.conn = conn
	b.writing.Unlock()
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-serving.Done():
				// Closing conn unblocks the active ReadMessage call.
				conn.Close()
				return
			case <-ticker.C:
				check := frame{Command: ping, Body: json.RawMessage("{}")}
				check.Headers.Request = ping + "-" + strs.Random(16)
				b.write(check)
			}
		}
	}()
	for {
		conn.SetReadDeadline(time.Now().Add(3 * pingEvery))
		f, ok, err := b.next(conn)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		switch f.Command {
		case callback, oldStyle:
			b.arrived(f)
		case happened:
			var event struct {
				Kind string `json:"event_type"`
			}
			json.Unmarshal(f.Body, &event)
			// Only one active WebSocket connection is allowed per bot; abort on displacement to avoid reconnect loops.
			if event.Kind == "disconnected_event" {
				return &wire.Fatal{Err: gateway.Contend(errors.New("Another client connected as this WeCom bot (only one active connection is " +
					"allowed). Stop the other client."))}
			}
		case ping:
		default:
			b.mu.Lock()
			waiting := b.pending[f.Headers.Request]
			delete(b.pending, f.Headers.Request)
			b.mu.Unlock()
			if waiting != nil {
				waiting <- f
			}
		}
	}
}

// write serializes JSON frame writes to the active WebSocket connection.
func (b *bot) write(f frame) error {
	b.writing.Lock()
	defer b.writing.Unlock()
	if b.conn == nil {
		return gateway.ErrOffline
	}
	b.conn.SetWriteDeadline(time.Now().Add(answerLimit))
	return b.conn.WriteJSON(f)
}

// request sends a WebSocket command frame and waits up to answerLimit for its correlated response.
func (b *bot) request(ctx context.Context, command, id string, body any) (frame, error) {
	encoded, err := json.Marshal(body)
	if err != nil {
		return frame{}, err
	}
	waiting := make(chan frame, 1)
	b.mu.Lock()
	b.pending[id] = waiting
	b.mu.Unlock()
	out := frame{Command: command, Body: encoded}
	out.Headers.Request = id
	if err := b.write(out); err != nil {
		b.mu.Lock()
		delete(b.pending, id)
		b.mu.Unlock()
		return frame{}, err
	}
	select {
	case answer := <-waiting:
		if answer.Code == unsubscribed {
			b.unsubscribed()
		}
		if answer.Code != 0 {
			return answer, &refusal{code: answer.Code, message: answer.Message}
		}
		return answer, nil
	case <-ctx.Done():
	case <-time.After(answerLimit):
	}
	b.mu.Lock()
	delete(b.pending, id)
	b.mu.Unlock()
	if ctx.Err() != nil {
		return frame{}, ctx.Err()
	}
	return frame{}, errors.New("WeCom request timed out.")
}

// unsubscribed closes the rejected socket and clears stale request IDs so subsequent sends use push mode.
func (b *bot) unsubscribed() {
	b.writing.Lock()
	if b.conn != nil {
		b.conn.Close()
	}
	b.writing.Unlock()
	b.mu.Lock()
	b.requests, b.last, b.used, b.order = map[string]string{}, map[string]string{}, map[string]bool{}, nil
	// Every stream answers one of the requests just forgotten, so none can be grown or closed any more.
	for id := range b.streams {
		b.drop(id)
	}
	clear(b.seeded)
	b.mu.Unlock()
}

// refusal represents a non-zero errcode response from WeCom.
type refusal struct {
	code    int
	message string
}

func (r *refusal) Error() string {
	return fmt.Sprintf("WeCom error %d: %s", r.code, strs.Filled(r.message, "no reason given"))
}

func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: b.id, Name: "WeCom bot", Bot: true}
}

func (b *bot) Close() error {
	b.stop()
	select {
	case <-b.done:
	case <-time.After(5 * time.Second):
	}
	b.mu.Lock()
	for _, one := range b.streams {
		if one.timer != nil {
			one.timer.Stop()
		}
	}
	b.mu.Unlock()
	b.flush()
	b.delivering.Wait()
	return nil
}

// media represents a remote encrypted file or inline base64 attachment in a WeCom message.
type media struct {
	URL    string `json:"url"`
	Key    string `json:"aeskey"`
	Inline string `json:"base64"`
	Name   string `json:"filename"`
}

// worded holds the content field of text/voice WeCom message parts.
type worded struct {
	Content string `json:"content"`
}

// held represents a typed WeCom message part (text, voice, image, file, mixed, or appmsg).
type held struct {
	Type  string `json:"msgtype"`
	Text  worded `json:"text"`
	Voice worded `json:"voice"`
	Image *media `json:"image"`
	File  *media `json:"file"`
	Mixed struct {
		Items []held `json:"msg_item"`
	} `json:"mixed"`
	App struct {
		Title string `json:"title"`
		Image *media `json:"image"`
		File  *media `json:"file"`
	} `json:"appmsg"`
}

// incoming decodes an incoming WeCom bot callback message.
type incoming struct {
	held
	ID       string `json:"msgid"`
	Chat     string `json:"chatid"`
	ChatType string `json:"chattype"`
	From     struct {
		User string `json:"userid"`
	} `json:"from"`
	Quote *held `json:"quote"`
}

// called matches leading @mention prefixes in group chat messages.
var called = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^@\S+\s*`) })

// arrived decodes an incoming WeCom callback frame, records its req_id for replies, and queues it for batching.
func (b *bot) arrived(f frame) {
	var m incoming
	if json.Unmarshal(f.Body, &m) != nil {
		return
	}
	request := f.Headers.Request
	id := strs.Filled(m.ID, request)
	chat := gateway.Chat{ID: strs.Filled(m.Chat, m.From.User), Kind: gateway.Direct}
	if strings.EqualFold(m.ChatType, "group") {
		chat.Kind = gateway.Group
	}
	if chat.ID == "" || id == "" {
		return
	}
	b.mu.Lock()
	if request != "" {
		b.requests[id], b.last[chat.ID] = request, request
		if b.order = append(b.order, id); len(b.order) > mostKnown {
			evicted := b.requests[b.order[0]]
			delete(b.used, evicted)
			b.unseed(evicted)
			delete(b.requests, b.order[0])
			b.order = b.order[1:]
		}
	}
	b.mu.Unlock()
	// Group bots only receive messages that @mention them.
	out := gateway.Message{ID: id, Chat: chat, From: gateway.Person{ID: m.From.User, Name: m.From.User}, Mentioned: true, Time: time.Now()}
	text, files := b.read(m.held)
	if chat.Kind == gateway.Group {
		text = called().ReplaceAllString(text, "")
	}
	out.Text, out.Files = strings.TrimSpace(text), files
	if m.Quote != nil {
		quoted, quotedFiles := b.read(*m.Quote)
		out.Files = append(out.Files, quotedFiles...)
		if quoted = strings.TrimSpace(quoted); quoted != "" {
			if out.Text == "" && len(out.Files) == 0 {
				out.Text = quoted
			} else {
				out.Reply = &gateway.Quote{ID: "quote:" + id, Text: quoted}
			}
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	b.gather(out)
}

// gathered buffers consecutive message parts from one sender in a chat before dispatching.
type gathered struct {
	message gateway.Message
	arrival int64
	last    int
	timer   *time.Timer
}

// gather coalesces split long messages and file-then-caption pairs from the same sender before calling Receive.
func (b *bot) gather(message gateway.Message) {
	key := message.Chat.ID + "\n" + message.From.ID
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	if b.link.Context().Err() != nil {
		b.arrivals++
		waiting := &gathered{message: message, arrival: b.arrivals}
		b.mu.Unlock()
		b.deliver(waiting)
		return
	}
	batch := b.gathering[key]
	if batch == nil {
		b.arrivals++
		batch = &gathered{message: message, arrival: b.arrivals}
	} else {
		batch.timer.Stop()
		joined := &batch.message
		joined.Text = strings.TrimSpace(joined.Text + "\n" + message.Text)
		joined.Files = append(joined.Files, message.Files...)
		if joined.Reply == nil {
			joined.Reply = message.Reply
		}
	}
	batch.last = utf8.RuneCountInString(message.Text)
	wait := b.textWait
	switch {
	case batch.message.Text == "":
		wait = fileWait
	case batch.last >= cutAt:
		wait = b.longWait
	}
	if wait <= 0 {
		delete(b.gathering, key)
		b.mu.Unlock()
		b.deliver(batch)
		return
	}
	b.gathering[key] = batch
	batch.timer = time.AfterFunc(wait, func() {
		b.mu.Lock()
		if b.closed || b.gathering[key] != batch {
			b.mu.Unlock()
			return
		}
		delete(b.gathering, key)
		b.delivering.Add(1)
		b.mu.Unlock()
		defer b.delivering.Done()
		b.deliver(batch)
	})
	b.mu.Unlock()
}

// read extracts text and gateway.File attachments from a WeCom message part.
func (b *bot) read(h held) (string, []gateway.File) {
	var words []string
	var files []gateway.File
	add := func(kind string, m *media) {
		if file, ok := b.file(kind, m); ok {
			files = append(files, file)
		}
	}
	switch strings.ToLower(h.Type) {
	case "mixed":
		for _, item := range h.Mixed.Items {
			text, more := b.read(item)
			words, files = append(words, text), append(files, more...)
		}
	case "voice":
		// WeCom provides speech-to-text transcripts for voice messages without audio bytes.
		words = append(words, h.Voice.Content)
	case "appmsg":
		words = append(words, h.App.Title)
		if h.App.File != nil {
			add(gateway.Document, h.App.File)
		} else {
			add(gateway.Image, h.App.Image)
		}
	case "file":
		add(gateway.Document, h.File)
	default:
		words = append(words, h.Text.Content)
		add(gateway.Image, h.Image)
	}
	var said []string
	for _, word := range words {
		if word != "" {
			said = append(said, word)
		}
	}
	return strings.Join(said, "\n"), files
}

// file converts a WeCom media descriptor into a gateway.File, writing inline base64 payloads to disk
// and packing remote decryption keys into file.ID for Fetch.
func (b *bot) file(kind string, m *media) (gateway.File, bool) {
	if m == nil {
		return gateway.File{}, false
	}
	name := strs.Filled(m.Name, map[string]string{gateway.Image: "image.jpg"}[kind], "file")
	file := gateway.File{Kind: kind, Name: name}
	if kind == gateway.Document {
		file.Kind = gateway.KindOf(name)
	}
	if m.Inline != "" {
		_, encoded, found := strings.Cut(m.Inline, ",")
		if !found {
			encoded = m.Inline
		}
		data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
		folder := filepath.Join(b.link.Folder(), "media", time.Now().Format("2006-01-02"))
		if err != nil || os.MkdirAll(folder, 0o700) != nil {
			return gateway.File{}, false
		}
		file.Path, file.Size = filepath.Join(folder, strs.Random(8)+"-"+filepath.Base(name)), int64(len(data))
		return file, os.WriteFile(file.Path, data, 0o600) == nil
	}
	if m.URL == "" {
		return gateway.File{}, false
	}
	// The AES key may be URL-escaped in the payload.
	key, err := url.QueryUnescape(m.Key)
	if err != nil {
		key = m.Key
	}
	file.ID = key + "|" + m.URL
	return file, true
}

// Fetch downloads and decrypts an incoming WeCom media file.
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	key, address, _ := strings.Cut(file.ID, "|")
	body, _, err := b.link.Open(ctx, gateway.File{URL: address})
	if err != nil {
		return nil, err
	}
	if key == "" {
		return body, nil
	}
	defer body.Close()
	sealed, err := io.ReadAll(io.LimitReader(body, fileLimit+1024))
	if err != nil {
		return nil, err
	}
	plain, err := decryptFile(sealed, key)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(strings.NewReader(string(plain))), nil
}
