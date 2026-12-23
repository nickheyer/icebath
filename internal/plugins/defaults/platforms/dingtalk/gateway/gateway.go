package gateway

import (
	"context"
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
	"unicode"

	"github.com/gorilla/websocket"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	dingconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/dingtalk/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit is the maximum characters per DingTalk message before splitting.
const messageLimit = 5000

// callLimit bounds DingTalk HTTP API requests.
const callLimit = 60 * time.Second

// messagesTopic is the DingTalk Stream callback topic for incoming bot messages.
const messagesTopic = "/v1.0/im/bot/messages/get"

// Stream heartbeat interval and button choice expiration TTL.
const (
	pingEvery  = 30 * time.Second
	choicesFor = 24 * time.Hour
)

const hint = "You are in DingTalk. Markdown is shown: headings, bold, italic, links, lists and quotes. Tables are shown as a plain " +
	"text block. Keep replies short. To send a file, put MEDIA:/absolute/path on its own line: images show in the chat and other " +
	"files arrive as documents."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         dingconfig.Name,
		Title:        "DingTalk",
		About:        "Your DingTalk robot",
		VoiceFormat:  "ogg",
		VoiceLongest: time.Minute,
		Limit:        messageLimit,
		Render:       func(markdown string) string { return drawn(markup.Render(markdown, markup.Tableless)) },
		Buttons:      true,
		Hint:         hint,
		Access:       dingconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(dingconfig.ClientID)) != "" && strings.TrimSpace(cfg.GetString(dingconfig.ClientSecret)) != ""
		},
		Connect: connect,
	})
}

// numbered matches numbered list items so blank lines can be inserted for DingTalk Markdown rendering.
var numbered = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^\d+\.\s`) })

// drawn normalizes Markdown for DingTalk by separating numbered lists with blank lines and unindenting code fences.
func drawn(markdown string) string {
	lines := strings.Split(markdown, "\n")
	out := make([]string, 0, len(lines))
	item := numbered()
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if i > 0 {
			if before := strings.TrimSpace(lines[i-1]); before != "" && item.MatchString(trimmed) && !item.MatchString(before) {
				out = append(out, "")
			}
		}
		if strings.HasPrefix(trimmed, "```") {
			line = strings.TrimLeftFunc(line, unicode.IsSpace)
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// conversation stores cached metadata required to reply to a DingTalk chat.
type conversation struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	// Staff ID for direct chats.
	Staff string `json:"staff,omitempty"`
}

// choices tracks pending quick-reply button labels and their associated callback data.
type choices struct {
	message string
	// Callback payload mapped by button label.
	data map[string]string
	at   time.Time
}

// robot represents a connected DingTalk Stream bot instance.
type robot struct {
	link                        *gateway.Link
	api, oapi, id, secret, code string
	template                    string
	client                      *http.Client
	token                       *wire.Token

	mu sync.Mutex
	// Persisted chat metadata keyed by conversation ID.
	chats map[string]conversation
	// Pending button choices keyed by chat ID.
	waiting map[string]choices
	// Active streaming AI cards keyed by track ID, finalized after inactivity.
	cards map[string]*card
	stop  context.CancelFunc
	done  chan struct{}
}

// cardRobot wraps robot to enable streaming replies via DingTalk AI cards.
type cardRobot struct{ *robot }

// connect authenticates the DingTalk robot, opens the initial Stream WebSocket, and starts listening.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	r := &robot{link: link, api: strings.TrimRight(cfg.GetString(dingconfig.APIURL), "/"),
		oapi: strings.TrimRight(cfg.GetString(dingconfig.OAPIURL), "/"),
		id:   strings.TrimSpace(cfg.GetString(dingconfig.ClientID)), secret: strings.TrimSpace(cfg.GetString(dingconfig.ClientSecret)),
		template: strings.TrimSpace(cfg.GetString(dingconfig.CardTemplate)), client: link.Client(0),
		chats: map[string]conversation{}, waiting: map[string]choices{}, cards: map[string]*card{}, done: make(chan struct{})}
	r.code = strings.TrimSpace(cfg.GetString(dingconfig.RobotCode))
	r.token = &wire.Token{Fetch: r.signIn}
	if _, err := r.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 {
			return nil, fmt.Errorf("DingTalk rejected client ID and secret: %s. Check them in /settings dingtalk.", said(failed))
		}
		return nil, fmt.Errorf("Cannot reach DingTalk to sign in: %w. Check internet connectivity.", err)
	}
	if data, err := os.ReadFile(r.chatsPath()); err == nil {
		json.Unmarshal(data, &r.chats)
	}
	// Open the initial WebSocket synchronously so permission/config errors fail connect immediately.
	conn, err := r.dial(ctx)
	if err != nil {
		if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
			return nil, fatal.Err
		}
		return nil, err
	}
	running, stop := context.WithCancel(link.Context())
	r.stop = stop
	go func() {
		defer close(r.done)
		r.listen(running, conn)
	}()
	// Enable streaming card replies only when a card template ID is configured.
	if r.template != "" {
		return cardRobot{r}, nil
	}
	return r, nil
}

// said extracts a concise error message from a DingTalk API error body.
func said(failed *wire.Error) string {
	var body struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	json.Unmarshal([]byte(failed.Body), &body)
	return strs.Line(strs.Filled(body.Message, body.Code, failed.Error()))
}

// signIn fetches an OAuth access token from DingTalk.
func (r *robot) signIn(ctx context.Context) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var granted struct {
		Token   string `json:"accessToken"`
		Seconds int    `json:"expireIn"`
	}
	err := wire.JSON(ctx, r.client, http.MethodPost, r.api+"/v1.0/oauth2/accessToken", nil, map[string]string{"appKey": r.id,
		"appSecret": r.secret}, &granted)
	return granted.Token, time.Duration(granted.Seconds) * time.Second, err
}

// call invokes the DingTalk API with bearer auth, refreshing the cached token once on 401.
func (r *robot) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	for try := 0; ; try++ {
		token, err := r.token.Get(ctx)
		if err != nil {
			return err
		}
		err = wire.JSON(ctx, r.client, method, r.api+path, http.Header{"x-acs-dingtalk-access-token": {token}}, body, out)
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized && try == 0 {
			r.token.Drop()
			continue
		}
		return err
	}
}

// chatsPath returns the path to the persisted chat metadata file.
func (r *robot) chatsPath() string {
	return filepath.Join(r.link.Folder(), "conversations.json")
}

func (r *robot) Identity() gateway.Person {
	return gateway.Person{ID: r.code, Name: "DingTalk robot", Bot: true}
}

func (r *robot) Close() error {
	r.stop()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
	}
	r.mu.Lock()
	for _, shown := range r.cards {
		shown.timer.Stop()
	}
	r.mu.Unlock()
	return nil
}

// dial opens a DingTalk Stream WebSocket connection; 4xx errors (except 429) are marked fatal.
func (r *robot) dial(ctx context.Context) (*websocket.Conn, error) {
	var opened struct {
		Endpoint string `json:"endpoint"`
		Ticket   string `json:"ticket"`
	}
	asking, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	err := wire.JSON(asking, r.client, http.MethodPost, r.api+"/v1.0/gateway/connections/open", nil, map[string]any{"clientId": r.id,
		"clientSecret": r.secret, "ua": "icebath", "subscriptions": []map[string]string{{"type": "CALLBACK", "topic": messagesTopic}}}, &opened)
	if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 && failed.Status != http.StatusTooManyRequests {
		return nil, &wire.Fatal{Err: fmt.Errorf("DingTalk refused stream connection: %s. Enable Stream mode for the robot in the "+
			"developer console.", said(failed))}
	}
	if err != nil {
		return nil, fmt.Errorf("Failed to request DingTalk stream connection: %w; retrying.", err)
	}
	if opened.Endpoint == "" {
		return nil, errors.New("DingTalk returned an empty stream endpoint.")
	}
	conn, err := wire.Dial(ctx, r.link.Env(), opened.Endpoint+"?ticket="+url.QueryEscape(opened.Ticket), nil)
	if err != nil {
		return nil, fmt.Errorf("Failed to connect to DingTalk stream: %w; retrying.", err)
	}
	return conn, nil
}

// listen reads Stream frames and reconnects with exponential backoff on disconnect.
func (r *robot) listen(ctx context.Context, conn *websocket.Conn) {
	for {
		began := time.Now()
		err := r.serve(ctx, conn)
		conn.Close()
		if ctx.Err() != nil {
			return
		}
		for tries := 1; ; tries++ {
			// Reconnect quickly after a clean server-requested disconnect or a long-lived connection.
			wait := wire.Backoff(tries, 2*time.Minute)
			if tries == 1 && (err == nil || time.Since(began) > time.Minute) {
				wait = time.Second
			}
			if err != nil {
				r.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("DingTalk Stream disconnected")
			}
			if !wire.Sleep(ctx, wait) {
				return
			}
			if conn, err = r.dial(ctx); err == nil {
				break
			}
			if fatal, ok := errors.AsType[*wire.Fatal](err); ok {
				r.link.Lost(fatal.Err)
				return
			}
		}
	}
}

// frame represents a DingTalk Stream protocol frame.
type frame struct {
	Type    string `json:"type"`
	Headers struct {
		Topic     string `json:"topic"`
		MessageID string `json:"messageId"`
	} `json:"headers"`
	Data string `json:"data"`
}

// serve processes Stream frames and sends acknowledgments, returning nil on server disconnect requests.
func (r *robot) serve(ctx context.Context, conn *websocket.Conn) error {
	var writing sync.Mutex
	serving, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		ticker := time.NewTicker(pingEvery)
		defer ticker.Stop()
		for {
			select {
			case <-serving.Done():
				// Closing the socket unblocks the concurrent ReadMessage call.
				conn.Close()
				return
			case <-ticker.C:
				writing.Lock()
				conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
				writing.Unlock()
			}
		}
	}()
	// Reset read deadline on pongs as well as regular frames.
	alive := func(string) error { return conn.SetReadDeadline(time.Now().Add(3 * pingEvery)) }
	conn.SetPongHandler(alive)
	for {
		alive("")
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return err
		}
		var f frame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		answer := map[string]any{"code": http.StatusOK, "message": "OK", "data": f.Data,
			"headers": map[string]string{"contentType": "application/json", "messageId": f.Headers.MessageID}}
		switch {
		case f.Type == "CALLBACK" && f.Headers.Topic == messagesTopic:
			r.arrived([]byte(f.Data))
			answer["data"] = `{"response":{}}`
		case f.Type == "EVENT":
			answer["data"] = `{"status":"SUCCESS","message":"success"}`
		}
		writing.Lock()
		conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		err = conn.WriteJSON(answer)
		writing.Unlock()
		if err != nil {
			return err
		}
		if f.Type == "SYSTEM" && f.Headers.Topic == "disconnect" {
			return nil
		}
	}
}

// incoming represents an inbound DingTalk bot message payload.
type incoming struct {
	ID           string `json:"msgId"`
	Type         string `json:"msgtype"`
	Conversation string `json:"conversationId"`
	Kind         string `json:"conversationType"`
	Title        string `json:"conversationTitle"`
	Sender       string `json:"senderId"`
	Staff        string `json:"senderStaffId"`
	Nick         string `json:"senderNick"`
	Mentioned    bool   `json:"isInAtList"`
	Created      int64  `json:"createAt"`
	Text         struct {
		Content string `json:"content"`
	} `json:"text"`
	Content struct {
		Code        string  `json:"downloadCode"`
		Name        string  `json:"fileName"`
		Recognition string  `json:"recognition"`
		Duration    float64 `json:"duration"`
		// Document card title and custom action URL.
		Title  string `json:"title"`
		Action string `json:"biz_custom_action_url"`
		Rich   []struct {
			Text    string `json:"text"`
			Content string `json:"content"`
			Type    string `json:"type"`
			Code    string `json:"downloadCode"`
		} `json:"richText"`
	} `json:"content"`
	// Shared document card payload.
	Card *struct {
		Title   string          `json:"title"`
		Content json.RawMessage `json:"content"`
	} `json:"card"`
}

// opens extracts the URL from a DingTalk card content payload.
func opens(content json.RawMessage) string {
	var named struct {
		URL string `json:"url"`
		Doc string `json:"docUrl"`
	}
	var text string
	if json.Unmarshal(content, &text) != nil {
		json.Unmarshal(content, &named)
	} else if json.Unmarshal([]byte(strings.TrimSpace(text)), &named) != nil {
		return strings.TrimSpace(text)
	}
	return strs.Filled(named.URL, named.Doc)
}

// piece maps a DingTalk rich-text media type to a gateway file kind and default filename.
func piece(kind string) (string, string) {
	switch kind {
	case "video":
		return gateway.Video, "video.mp4"
	case "voice":
		return gateway.Voice, "voice.amr"
	case "audio":
		return gateway.Audio, "audio.amr"
	case "file":
		return gateway.Document, "file"
	}
	return gateway.Image, "image.png"
}

// arrived normalizes an inbound DingTalk message and dispatches it (or a button press) to the gateway link.
func (r *robot) arrived(data []byte) {
	var m incoming
	if json.Unmarshal(data, &m) != nil || m.Conversation == "" {
		return
	}
	chat := gateway.Chat{ID: m.Conversation, Kind: gateway.Group, Title: m.Title}
	if m.Kind == "1" {
		chat.Kind, chat.Title = gateway.Direct, m.Nick
	}
	r.learn(chat, m.Staff)
	from := gateway.Person{ID: strs.Filled(m.Staff, m.Sender), Name: m.Nick, Aliases: []string{m.Sender}}
	out := gateway.Message{ID: m.ID, Chat: chat, From: from, Mentioned: m.Mentioned || chat.Kind == gateway.Direct}
	if m.Created > 0 {
		out.Time = time.UnixMilli(m.Created)
	}
	switch m.Type {
	case "text":
		out.Text = strings.TrimSpace(m.Text.Content)
	case "richText":
		var text strings.Builder
		for _, part := range m.Content.Rich {
			if part.Code != "" {
				kind, name := piece(part.Type)
				out.Files = append(out.Files, gateway.File{Kind: kind, Name: name, ID: part.Code})
				continue
			}
			text.WriteString(strs.Filled(part.Text, part.Content))
		}
		out.Text = strings.TrimSpace(text.String())
	case "picture", "image":
		out.Files = []gateway.File{{Kind: gateway.Image, Name: strs.Filled(m.Content.Name, "image.png"), ID: m.Content.Code}}
	case "card":
		if m.Card == nil {
			break
		}
		if shared := strings.TrimSpace(m.Card.Title + " " + opens(m.Card.Content)); shared != "" {
			out.Text = "[The user shared a document: " + shared + "]"
		}
	case "interactiveCard":
		if shared := strings.TrimSpace(m.Content.Title + " " + m.Content.Action); shared != "" {
			out.Text = "[The user shared a document card: " + shared + "]"
		}
	case "audio":
		out.Files = []gateway.File{{Kind: gateway.Voice, Name: "voice.amr", Seconds: m.Content.Duration / 1000, ID: m.Content.Code}}
		// Include DingTalk's automatic speech-to-text transcript if available.
		if heard := strings.TrimSpace(m.Content.Recognition); heard != "" {
			out.Text = heard
		}
	case "video":
		out.Files = []gateway.File{{Kind: gateway.Video, Name: "video.mp4", Seconds: m.Content.Duration / 1000, ID: m.Content.Code}}
	case "file":
		out.Files = []gateway.File{{Kind: gateway.KindOf(m.Content.Name), Name: m.Content.Name, ID: m.Content.Code}}
	default:
		out.Text = "[Unsupported " + m.Type + " message]"
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	r.mu.Lock()
	waiting, ok := r.waiting[chat.ID]
	sends, tapped := waiting.data[out.Text]
	if ok && (tapped || time.Since(waiting.at) > choicesFor) {
		delete(r.waiting, chat.ID)
	}
	r.mu.Unlock()
	if ok && tapped && len(out.Files) == 0 {
		r.link.Receive(gateway.Message{ID: m.ID, Chat: chat, From: from, Time: out.Time, Press: &gateway.Press{Data: sends,
			Message: waiting.message}})
		return
	}
	r.link.Receive(out)
}

// learn persists updated chat metadata when a conversation changes.
func (r *robot) learn(chat gateway.Chat, staff string) {
	known := conversation{Kind: chat.Kind, Title: chat.Title}
	if chat.Kind == gateway.Direct {
		known.Staff = staff
	}
	r.mu.Lock()
	changed := r.chats[chat.ID] != known
	r.chats[chat.ID] = known
	var data []byte
	if changed {
		data, _ = json.MarshalIndent(r.chats, "", "  ")
	}
	r.mu.Unlock()
	if changed {
		if err := fsx.Write(r.chatsPath(), data, 0o600); err != nil {
			r.link.Log().Warn().Err(err).Msg("Failed to save DingTalk chats")
		}
	}
}

// Fetch downloads an inbound DingTalk file attachment by its download code.
func (r *robot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var found struct {
		URL string `json:"downloadUrl"`
	}
	if err := r.call(ctx, http.MethodPost, "/v1.0/robot/messageFiles/download", map[string]string{"downloadCode": file.ID,
		"robotCode": r.code}, &found); err != nil {
		return nil, fmt.Errorf("DingTalk rejected file download: %w.", err)
	}
	if found.URL == "" {
		return nil, errors.New("DingTalk returned an empty file download URL.")
	}
	body, _, err := r.link.Open(ctx, gateway.File{URL: found.URL})
	return body, err
}

// Describe returns metadata for chat id.
func (r *robot) Describe(_ context.Context, id string) (gateway.Chat, error) {
	r.mu.Lock()
	known, ok := r.chats[id]
	r.mu.Unlock()
	switch {
	case ok:
		return gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title}, nil
	case strings.HasPrefix(id, "cid"):
		return gateway.Chat{ID: id, Kind: gateway.Group}, nil
	}
	return gateway.Chat{ID: id, Kind: gateway.Direct}, nil
}

// Chats returns all tracked DingTalk conversations.
func (r *robot) Chats(context.Context) ([]gateway.Chat, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]gateway.Chat, 0, len(r.chats))
	for id, known := range r.chats {
		out = append(out, gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title})
	}
	return out, nil
}
