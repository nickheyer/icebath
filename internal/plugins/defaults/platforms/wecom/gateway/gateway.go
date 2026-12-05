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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	wecomconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit is the most characters the bot puts in one message, and appLimit is the most bytes an app puts in one, under WeCom's
// documented 2,048 byte limit for an app's text message, past which WeCom truncates it. The host splits a longer reply into several
// messages.
const (
	messageLimit = 4000
	appLimit     = 2000
)

// How long the bot's socket waits for an answer, how often it is checked, and how many messages are remembered to answer
const (
	answerLimit = 15 * time.Second
	pingEvery   = 30 * time.Second
	mostKnown   = 1000
)

// What the socket carries
const (
	subscribe = "aibot_subscribe"
	callback  = "aibot_msg_callback"
	oldStyle  = "aibot_callback"
	happened  = "aibot_event_callback"
	respond   = "aibot_respond_msg"
	push      = "aibot_send_msg"
	ping      = "ping"
)

// Codes WeCom answers with for a reply that can be written on no more
var expired = map[int]bool{846608: true, 846604: true}

// Code WeCom answers with on a socket it no longer sends to
const unsubscribed = 846609

// Addresses of WeCom's console where a bot is made by a code scanned with WeCom, how often the console is asked whether the code was
// scanned, and how long that is waited for
const (
	makeAddress = "https://work.weixin.qq.com/ai/qc/generate"
	madeAddress = "https://work.weixin.qq.com/ai/qc/query_result"
	scanAddress = "https://work.weixin.qq.com/ai/qc/gen"
	scanPause   = 3 * time.Second
	scanLimit   = 5 * time.Minute
)

// How long a file that came without words waits for the words WeCom sends after it, and the characters of a part at which WeCom cut a
// longer message
const (
	fileWait = 800 * time.Millisecond
	cutAt    = 3900
)

const hint = "You are in WeCom. Markdown is shown: headings, bold, links, quotes, code and blocks of code. Tables are shown as a block " +
	"of plain text. Keep replies short. To send a file, put MEDIA:/absolute/path on its own line: images and videos up to 10 MB " +
	"show in the chat, other files up to 20 MB arrive as documents, and only AMR recordings play as voice messages."

const callbackHint = "You are in a WeCom app, in plain text: no Markdown, because its markup would show literally. Keep replies short. " +
	"To send a file, put MEDIA:/absolute/path on its own line: images up to 10 MB and MP4 videos show in the chat, other files up " +
	"to 20 MB arrive as documents, and only AMR recordings play as voice messages."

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
		// A bot needs nothing set: one is made by a code once the app is turned on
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

// One frame of the bot's socket
type frame struct {
	Command string `json:"cmd,omitempty"`
	Headers struct {
		Request string `json:"req_id"`
	} `json:"headers"`
	Body    json.RawMessage `json:"body,omitempty"`
	Code    int             `json:"errcode"`
	Message string          `json:"errmsg"`
}

// A reply that is being written into a message of WeCom's: the request it answers, its own id, what it shows, when it began and how
// many changes of it were sent
type stream struct {
	request, id, content string
	began                time.Time
	frames               int
	timer                *time.Timer
}

// What a bot made here is known by, kept in the profile's folder
type made struct {
	ID     string `json:"bot_id"`
	Secret string `json:"secret"`
}

// A profile's bot in WeCom
type bot struct {
	link    *gateway.Link
	client  *http.Client
	address string
	device  string
	// How long the rest of a message is waited for, and how long after a part that filled a whole message
	textWait, longWait time.Duration

	// The socket that is open, and what keeps two frames from being written at once
	conn    *websocket.Conn
	writing sync.Mutex

	mu sync.Mutex
	// What the bot is registered as and its secret, and whether the bot was made here by a scanned code
	id, secret string
	made       bool
	// What waits for WeCom's answer, by the id the request went out under
	pending map[string]chan frame
	// The id each message of a person came in under, which a reply to it goes out under, and the last one of each chat
	requests map[string]string
	order    []string
	last     map[string]string
	// Requests a reply was already written into, as each takes one
	used map[string]bool
	// Replies that are still being written, by the id their message is known by
	streams map[string]*stream
	// Messages still being gathered, by the chat and the user
	gathering map[string]*gathered
	stop      context.CancelFunc
	done      chan struct{}
}

// Opens the bot's socket and signs it in, which says whether WeCom takes the secret. With no id and secret set the bot is the one made
// here before, otherwise one is made by a code the user scans, and the socket opens once they did
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, client: link.Client(0), device: "icebath-" + strs.Random(12), pending: map[string]chan frame{},
		requests: map[string]string{}, last: map[string]string{}, used: map[string]bool{}, streams: map[string]*stream{},
		gathering: map[string]*gathered{}, done: make(chan struct{})}
	b.address = strings.TrimSpace(cfg.GetString(wecomconfig.SocketURL))
	b.textWait, b.longWait = cfg.GetDuration(wecomconfig.TextWait), cfg.GetDuration(wecomconfig.LongTextWait)
	b.id, b.secret = strings.TrimSpace(cfg.GetString(wecomconfig.BotID)), strings.TrimSpace(cfg.GetString(wecomconfig.Secret))
	if b.id == "" || b.secret == "" {
		var kept made
		b.made, b.id, b.secret = true, "", ""
		if data, err := os.ReadFile(b.kept()); err == nil && json.Unmarshal(data, &kept) == nil {
			b.id, b.secret = strings.TrimSpace(kept.ID), strings.TrimSpace(kept.Secret)
		}
	}
	running, stop := context.WithCancel(link.Context())
	b.stop = stop
	if b.id == "" || b.secret == "" {
		code, err := b.code(ctx)
		if err != nil {
			stop()
			return nil, err
		}
		go func() {
			defer close(b.done)
			if !b.await(running, code) {
				return
			}
			conn, err := b.dial(running)
			if err != nil {
				if running.Err() == nil {
					b.link.Lost(b.refused(err))
				}
				return
			}
			b.listen(running, conn)
		}()
		return b, nil
	}
	conn, err := b.dial(ctx)
	if err != nil {
		stop()
		return nil, b.refused(err)
	}
	go func() {
		defer close(b.done)
		b.listen(running, conn)
	}()
	return b, nil
}

// File of the profile's folder the bot made here is kept in
func (b *bot) kept() string {
	return filepath.Join(b.link.Folder(), "bot.json")
}

// What a failed sign-in comes to: a secret WeCom does not take says so, and a bot made here that WeCom no longer takes is forgotten, so
// the next try makes a new one
func (b *bot) refused(err error) error {
	fatal, ok := errors.AsType[*wire.Fatal](err)
	if !ok {
		return err
	}
	if b.made {
		os.Remove(b.kept())
		return errors.New("WeCom no longer takes the bot that was made here, so a new one is made with the next try.")
	}
	return fatal.Err
}

// Asks WeCom's console for a code that makes a bot and tells the user to scan it, giving back the code the bot is then asked for by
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
		return "", fmt.Errorf("WeCom could not be asked for a code to make a bot with: %w", err)
	}
	code := strings.TrimSpace(asked.Data.Code)
	if code == "" || strings.TrimSpace(asked.Data.Auth) == "" {
		return "", errors.New("WeCom did not return a code for creating a bot.")
	}
	b.link.Tell("To make a WeCom bot, open this address and scan the code it shows with WeCom on your phone: " + scanAddress + "?" +
		url.Values{"source": {"icebath"}, "scode": {code}}.Encode())
	return code, nil
}

// Waits for the user to scan the code, and keeps the bot it made in the profile's folder. false when the connection ended or nobody
// scanned in time, which ends the connection so the next try shows a new code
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
		// A code not yet scanned, and an ask that failed, are asked about again
		if err != nil || !strings.EqualFold(strings.TrimSpace(result.Data.Status), "success") {
			continue
		}
		b.link.Tell("")
		shown := result.Data.Bot
		id, secret := strs.Filled(strings.TrimSpace(shown.ID), strings.TrimSpace(shown.Named)), strings.TrimSpace(shown.Secret)
		if id == "" || secret == "" {
			b.link.Lost(errors.New("WeCom said the code was scanned but did not return a bot. A new code comes with the next try."))
			return false
		}
		data, _ := json.MarshalIndent(made{ID: id, Secret: secret}, "", "  ")
		if err := fsx.Write(b.kept(), data, 0o600); err != nil {
			b.link.Log().Warn().Err(err).Msg("The WeCom bot made here could not be kept, so a new one is made next time")
		}
		b.mu.Lock()
		b.id, b.secret = id, secret
		b.mu.Unlock()
		b.link.Log().Info().Str("bot", id).Msg("A WeCom bot was made")
		return true
	}
	if ctx.Err() == nil {
		b.link.Tell("")
		b.link.Lost(errors.New("The code that makes a WeCom bot was not scanned in time. A new one comes with the next try."))
	}
	return false
}

// Opens a socket and signs the bot in on it. A secret WeCom does not take is a *wire.Fatal
func (b *bot) dial(ctx context.Context) (*websocket.Conn, error) {
	b.mu.Lock()
	id, secret := b.id, b.secret
	b.mu.Unlock()
	conn, err := wire.Dial(ctx, b.link.Env(), b.address, nil)
	if err != nil {
		return nil, fmt.Errorf("WeCom could not be reached: %w", err)
	}
	request := subscribe + "-" + strs.Random(16)
	body, _ := json.Marshal(map[string]string{"bot_id": id, "secret": secret, "device_id": b.device})
	hello := frame{Command: subscribe, Body: body}
	hello.Headers.Request = request
	conn.SetWriteDeadline(time.Now().Add(answerLimit))
	if err := conn.WriteJSON(hello); err != nil {
		conn.Close()
		return nil, fmt.Errorf("WeCom could not be reached: %w", err)
	}
	// What arrives before the answer to the sign-in is nothing to act on yet
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	for {
		answer, ok, err := b.next(conn)
		if err != nil {
			conn.Close()
			return nil, fmt.Errorf("WeCom did not answer the bot's sign-in: %w", err)
		}
		if !ok || answer.Headers.Request != request || answer.Command == ping {
			continue
		}
		if answer.Code != 0 {
			conn.Close()
			return nil, &wire.Fatal{Err: fmt.Errorf("WeCom does not take the bot's id and secret: %s. Check them in /settings wecom.",
				strs.Filled(answer.Message, "no reason given"))}
		}
		conn.SetReadDeadline(time.Time{})
		return conn, nil
	}
}

// Hears on the socket until the connection ends, opening a new one after a wait each time it falls, the wait growing with each fall in
// a row. A socket WeCom ends for good, or a sign-in it no longer takes, ends the connection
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
		defer b.fail(errors.New("the connection to WeCom fell"))
		return b.serve(ctx, conn)
	}, func(err error, wait time.Duration) {
		b.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to WeCom fell")
	})
	if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
		b.link.Lost(fatal.Err)
	}
}

// Fails everything that waits for an answer on a socket that is gone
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

// Reads one frame of the socket, false for one that is no JSON. WeCom writes some frames with control characters left raw inside their
// text, which are read as the escapes they stand for
func (b *bot) next(conn *websocket.Conn) (frame, bool, error) {
	_, data, err := conn.ReadMessage()
	if err != nil {
		return frame{}, false, err
	}
	var f frame
	if json.Unmarshal(data, &f) == nil || json.Unmarshal(escaped(data), &f) == nil {
		return f, true, nil
	}
	b.link.Log().Warn().Int("size", len(data)).Msg("A WeCom frame that was not JSON was left out")
	return frame{}, false, nil
}

// The JSON with the control characters inside its strings written as escapes, and the bytes that are no UTF-8 replaced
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

// Reads one socket until it fails: answers go to what waits for them, and what people wrote to the host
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
				// Closing the socket ends the read that waits on it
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
			// WeCom keeps one socket per bot, and tells the one it drops for another
			if event.Kind == "disconnected_event" {
				return &wire.Fatal{Err: errors.New("Another program connected as this WeCom bot, which only one can at a time. Stop the other one.")}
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

// Writes one frame on the socket that is open
func (b *bot) write(f frame) error {
	b.writing.Lock()
	defer b.writing.Unlock()
	if b.conn == nil {
		return gateway.ErrOffline
	}
	b.conn.SetWriteDeadline(time.Now().Add(answerLimit))
	return b.conn.WriteJSON(f)
}

// Sends a request under an id and waits for WeCom's answer to it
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
	return frame{}, errors.New("WeCom did not answer in time.")
}

// Lets go of a socket WeCom no longer sends to, so a new one is opened, and of the messages it brought: their requests take no answer
// on the new one, so what answers them goes out on the bot's own accord
func (b *bot) unsubscribed() {
	b.writing.Lock()
	if b.conn != nil {
		b.conn.Close()
	}
	b.writing.Unlock()
	b.mu.Lock()
	b.requests, b.last, b.used, b.order = map[string]string{}, map[string]string{}, map[string]bool{}, nil
	b.mu.Unlock()
}

// An answer of WeCom's that is no success
type refusal struct {
	code    int
	message string
}

func (r *refusal) Error() string {
	return fmt.Sprintf("WeCom answered %d: %s", r.code, strs.Filled(r.message, "no reason given"))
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
	for _, batch := range b.gathering {
		batch.timer.Stop()
	}
	b.mu.Unlock()
	return nil
}

// Something a message holds that is kept elsewhere or inside the message itself
type media struct {
	URL    string `json:"url"`
	Key    string `json:"aeskey"`
	Inline string `json:"base64"`
	Name   string `json:"filename"`
}

// The text a part of a message holds
type worded struct {
	Content string `json:"content"`
}

// What a message holds, by its kind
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

// A message a user wrote, as WeCom tells of it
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

// The name that calls the bot at the start of a group's message, which is no part of what the user asks
var called = regexp.MustCompile(`^@\S+\s*`)

// Hands a message a user wrote to the host, and remembers what a reply to it goes out under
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
			delete(b.used, b.requests[b.order[0]])
			delete(b.requests, b.order[0])
			b.order = b.order[1:]
		}
	}
	b.mu.Unlock()
	// A group sends the bot only what names it
	out := gateway.Message{ID: id, Chat: chat, From: gateway.Person{ID: m.From.User, Name: m.From.User}, Mentioned: true, Time: time.Now()}
	text, files := b.read(m.held)
	if chat.Kind == gateway.Group {
		text = called.ReplaceAllString(text, "")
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

// Messages of one person in one chat that are still being gathered into one
type gathered struct {
	message gateway.Message
	// Characters of the last part, which say whether WeCom cut a longer message after it
	last  int
	timer *time.Timer
}

// Hands a message to the host once no more of the same user's came in the chat for a while. WeCom sends a long message in parts, and
// a file before the words that go with it, which are taken as one message: their texts joined in order and their files together
func (b *bot) gather(message gateway.Message) {
	key := message.Chat.ID + "\n" + message.From.ID
	b.mu.Lock()
	batch := b.gathering[key]
	if batch == nil {
		batch = &gathered{message: message}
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
		b.link.Receive(batch.message)
		return
	}
	b.gathering[key] = batch
	batch.timer = time.AfterFunc(wait, func() {
		b.mu.Lock()
		if b.gathering[key] != batch {
			b.mu.Unlock()
			return
		}
		delete(b.gathering, key)
		b.mu.Unlock()
		b.link.Receive(batch.message)
	})
	b.mu.Unlock()
}

// Reads what a message holds into text and the files it carries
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
		// WeCom writes down what it heard in a voice message, and hands over no sound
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

// A file a message carries: one kept at an address is fetched and decrypted when the host asks for it, and one inside the message is
// kept in the profile's folder at once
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
	// The key comes written the way an address would carry it
	key, err := url.QueryUnescape(m.Key)
	if err != nil {
		key = m.Key
	}
	file.ID = key + "|" + m.URL
	return file, true
}

// Reads the bytes of a file a user sent, decrypted with the key its message carried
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
