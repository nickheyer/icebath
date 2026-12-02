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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	dingconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/dingtalk/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds
const messageLimit = 5000

// Longest a call of the open platform may take
const callLimit = 60 * time.Second

// What the socket is asked to carry: the messages people write to the robot
const messagesTopic = "/v1.0/im/bot/messages/get"

// How often the socket is checked, and how long the choices under a message wait to be tapped
const (
	pingEvery  = 30 * time.Second
	choicesFor = 24 * time.Hour
)

const hint = "You are in DingTalk. Markdown is shown: headings, bold, italic, links, lists and quotes; tables are shown as a block of " +
	"plain text. Keep replies short. To send a file, put MEDIA:/absolute/path on a line of its own: images show in the chat and other " +
	"files arrive as documents."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         dingconfig.Name,
		Title:        "DingTalk",
		About:        "A robot of yours in DingTalk",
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

// A line that is an item of a numbered list
var numbered = regexp.MustCompile(`^\d+\.\s`)

// Markdown the way DingTalk draws it: a numbered list set apart from the line before it by a blank line, without which DingTalk draws
// no list, and the fence of a block of code at the start of its line
func drawn(markdown string) string {
	lines := strings.Split(markdown, "\n")
	out := make([]string, 0, len(lines))
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if i > 0 {
			if before := strings.TrimSpace(lines[i-1]); before != "" && numbered.MatchString(trimmed) && !numbered.MatchString(before) {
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

// A chat the robot heard from, with what it takes to write there
type conversation struct {
	Kind  string `json:"kind"`
	Title string `json:"title,omitempty"`
	// For a chat with one person, the staff id of that person, which a message for them is addressed to
	Staff string `json:"staff,omitempty"`
}

// The choices under a message, which a person answers by tapping one: the tap writes the label of the choice into the chat
type choices struct {
	message string
	// What each label sends back
	data map[string]string
	at   time.Time
}

// A profile's robot in DingTalk
type robot struct {
	link                        *gateway.Link
	api, oapi, id, secret, code string
	template                    string
	client                      *http.Client
	token                       *wire.Token

	mu sync.Mutex
	// Chats the robot heard from, kept in the profile's folder so they can be written to after a restart
	chats map[string]conversation
	// Choices that wait to be tapped, by chat
	waiting map[string]choices
	// Cards of replies, each closed a while after its last change, as DingTalk shows a card as being written until it is
	cards map[string]*card
	stop  context.CancelFunc
	done  chan struct{}
}

// A robot with a card template, whose replies are shown in cards that can be changed while they are written
type cardRobot struct{ *robot }

// Signs the robot in, which says whether DingTalk takes the app's secret, and opens the socket it hears on
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	r := &robot{link: link, api: strings.TrimRight(strs.Filled(cfg.GetString(dingconfig.APIURL), dingconfig.DefaultAPIURL), "/"),
		oapi: strings.TrimRight(strs.Filled(cfg.GetString(dingconfig.OAPIURL), dingconfig.DefaultOAPIURL), "/"),
		id:   strings.TrimSpace(cfg.GetString(dingconfig.ClientID)), secret: strings.TrimSpace(cfg.GetString(dingconfig.ClientSecret)),
		template: strings.TrimSpace(cfg.GetString(dingconfig.CardTemplate)), client: link.Client(0),
		chats: map[string]conversation{}, waiting: map[string]choices{}, cards: map[string]*card{}, done: make(chan struct{})}
	r.code = strs.Filled(strings.TrimSpace(cfg.GetString(dingconfig.RobotCode)), r.id)
	r.token = &wire.Token{Fetch: r.signIn}
	if _, err := r.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status/100 == 4 {
			return nil, fmt.Errorf("DingTalk does not take the app's client id and secret: %s. Check them in /settings dingtalk.", said(failed))
		}
		return nil, fmt.Errorf("DingTalk can't be reached to sign the robot in: %w. Check that this computer reaches the internet.", err)
	}
	if data, err := os.ReadFile(r.chatsPath()); err == nil {
		json.Unmarshal(data, &r.chats)
	}
	// The first socket is opened here, so an app that may not open one fails the connection with why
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
	// A reply is shown in a card while it is written only where the profile has a template to make cards from
	if r.template != "" {
		return cardRobot{r}, nil
	}
	return r, nil
}

// What DingTalk said went wrong, in its own words where it gave any
func said(failed *wire.Error) string {
	var body struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	json.Unmarshal([]byte(failed.Body), &body)
	return strs.Line(strs.Filled(body.Message, body.Code, failed.Error()))
}

// Asks DingTalk for a token of the app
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

// Calls the open platform with the robot's token, once more with a new token when DingTalk no longer takes the one kept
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

// File of the profile the chats the robot heard from are kept in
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

// Asks DingTalk where the robot's socket is and opens it. A refusal no later try mends is a *wire.Fatal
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
		return nil, &wire.Fatal{Err: fmt.Errorf("DingTalk gave the robot no connection: %s. Turn on Stream mode for the robot in the "+
			"developer console.", said(failed))}
	}
	if err != nil {
		return nil, fmt.Errorf("DingTalk can't be asked for a connection: %w. It is asked again after a wait.", err)
	}
	if opened.Endpoint == "" {
		return nil, errors.New("DingTalk named no address for the robot's connection.")
	}
	conn, err := wire.Dial(ctx, r.link.Env(), opened.Endpoint+"?ticket="+url.QueryEscape(opened.Ticket), nil)
	if err != nil {
		return nil, fmt.Errorf("The connection to DingTalk can't be opened: %w. It is opened again after a wait.", err)
	}
	return conn, nil
}

// Hears on the socket until the connection ends, opening a new one after a wait each time it falls
func (r *robot) listen(ctx context.Context, conn *websocket.Conn) {
	for {
		began := time.Now()
		err := r.serve(ctx, conn)
		conn.Close()
		if ctx.Err() != nil {
			return
		}
		for tries := 1; ; tries++ {
			// A socket DingTalk asked to be opened anew, or one that held for a while, is opened again at once
			wait := wire.Backoff(tries, 2*time.Minute)
			if tries == 1 && (err == nil || time.Since(began) > time.Minute) {
				wait = time.Second
			}
			if err != nil {
				r.link.Log().Warn().Err(err).Str("again", strs.Span(wait)).Msg("The connection to DingTalk fell")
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

// One frame of the socket
type frame struct {
	Type    string `json:"type"`
	Headers struct {
		Topic     string `json:"topic"`
		MessageID string `json:"messageId"`
	} `json:"headers"`
	Data string `json:"data"`
}

// Reads one socket until it fails, nil when DingTalk asked for it to be opened anew. Every frame is answered, as DingTalk sends
// again what it got no answer for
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
				// Closing the socket ends the read that waits on it
				conn.Close()
				return
			case <-ticker.C:
				writing.Lock()
				conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second))
				writing.Unlock()
			}
		}
	}()
	// The answer to a check shows the socket is alive, as any frame does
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

// A message a person wrote to the robot, as DingTalk tells of it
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
		// What a card of a document is called and the address it opens
		Title  string `json:"title"`
		Action string `json:"biz_custom_action_url"`
		Rich   []struct {
			Text    string `json:"text"`
			Content string `json:"content"`
			Type    string `json:"type"`
			Code    string `json:"downloadCode"`
		} `json:"richText"`
	} `json:"content"`
	// A document shared in the chat: its title, and its address or what holds the address
	Card *struct {
		Title   string          `json:"title"`
		Content json.RawMessage `json:"content"`
	} `json:"card"`
}

// The address a shared document opens: the text of the content, or the address the JSON in it names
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

// The kind of file a piece of a message of rich text is, by the type DingTalk gives it, with the name it is kept under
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

// Hands a message a person wrote to the host. A message that is the label of a choice that waits in the chat is the tap of that choice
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
			out.Text = "[The person shared a document: " + shared + "]"
		}
	case "interactiveCard":
		if shared := strings.TrimSpace(m.Content.Title + " " + m.Content.Action); shared != "" {
			out.Text = "[The person shared the card of a document: " + shared + "]"
		}
	case "audio":
		out.Files = []gateway.File{{Kind: gateway.Voice, Name: "voice.amr", Seconds: m.Content.Duration / 1000, ID: m.Content.Code}}
		// DingTalk writes down what it heard in a voice message
		if heard := strings.TrimSpace(m.Content.Recognition); heard != "" {
			out.Text = heard
		}
	case "video":
		out.Files = []gateway.File{{Kind: gateway.Video, Name: "video.mp4", Seconds: m.Content.Duration / 1000, ID: m.Content.Code}}
	case "file":
		out.Files = []gateway.File{{Kind: gateway.KindOf(m.Content.Name), Name: m.Content.Name, ID: m.Content.Code}}
	default:
		out.Text = "[The person sent a message of the kind " + m.Type + ", which can't be read here]"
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

// Remembers a chat the robot heard from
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
			r.link.Log().Warn().Err(err).Msg("The chats of DingTalk could not be kept")
		}
	}
}

// Reads the bytes of a file a person sent, which DingTalk hands out an address for by the code the message carried
func (r *robot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	var found struct {
		URL string `json:"downloadUrl"`
	}
	if err := r.call(ctx, http.MethodPost, "/v1.0/robot/messageFiles/download", map[string]string{"downloadCode": file.ID,
		"robotCode": r.code}, &found); err != nil {
		return nil, fmt.Errorf("DingTalk would not hand the file out: %w.", err)
	}
	if found.URL == "" {
		return nil, errors.New("DingTalk named no address for the file.")
	}
	body, _, err := r.link.Open(ctx, gateway.File{URL: found.URL})
	return body, err
}

// What the robot knows of a chat: the one it heard from, else a group by its id or the person a staff id names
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

// The chats the robot heard from
func (r *robot) Chats(context.Context) ([]gateway.Chat, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]gateway.Chat, 0, len(r.chats))
	for id, known := range r.chats {
		out = append(out, gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title})
	}
	return out, nil
}
