package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	bluebubblesconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit is the most characters icebath puts in one iMessage, past which iMessage folds a message. The host splits a longer reply
// into several messages.
const messageLimit = 4000

// Longest a call of the server's API may take, and the upload of a file
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// How long the sign of writing shows once it was last asked for: iMessage shows it until it is told to stop, and the host asks for it
// again every few seconds while a reply is written
const typingShown = 6 * time.Second

// Largest post of the server that is read
const maxPost = 8 << 20

// What the server tells of that is a message
var events = []string{"new-message", "updated-message"}

// Tapbacks of iMessage by the emoji that stand for them, the variation mark of an emoji left out, and by their names
var tapbacks = map[string]string{"❤": "love", "👍": "like", "✅": "like", "👎": "dislike", "😂": "laugh", "‼": "emphasize", "❗": "emphasize",
	"👀": "emphasize", "❓": "question", "love": "love", "like": "like", "dislike": "dislike", "laugh": "laugh", "emphasize": "emphasize",
	"question": "question"}

// Words in a message of a chat of several people that call the agent, as iMessage has no way to name it: icebath, or icebath agent,
// alone or after an at sign, with what follows such a call at the start of a message
var wake = regexp.MustCompile(`(?i)(^|[^\w@])@?icebath(\s+agent)?\b[,:\-]?`)

// A chat of several people has a guid with a plus between its semicolons, where one user's has a dash
const groupMark = ";+;"

const hint = "You are on iMessage, in plain text: no Markdown, because its markup would show literally. Keep replies short and " +
	"conversational, like a text thread: each paragraph arrives as a separate bubble. Write links as bare addresses, which " +
	"iMessage turns into links. To send a file, put MEDIA:/absolute/path on its own line: images show as photos and other " +
	"files arrive as attachments."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:   bluebubblesconfig.Name,
		Title:  "iMessage",
		About:  "Messages through a BlueBubbles server on your Mac",
		Limit:  messageLimit,
		Render: func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Hint:   hint,
		Access: bluebubblesconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)) != "" && cfg.GetString(bluebubblesconfig.Password) != ""
		},
		Connect: connect,
	})
}

// A profile's BlueBubbles server
type server struct {
	link           *gateway.Link
	base, password string
	client         *http.Client
	// The server runs the helper that lets it show writing, mark messages, start chats and answer one message in particular
	private bool
	// Messages that arrive are marked as read on the Mac
	receipts bool
	// Address of this computer the posts are taken on, and the address the server was told to post to
	address, hook string

	mu sync.Mutex
	// The chat each of the last messages was written in, for word of a message that names none, and when each was last changed, so
	// a change told of again is told to the host once
	where  map[string]gateway.Chat
	edited map[string]int64
	recent []string
	// Guids of the chats with the addresses sent to, and what takes the sign of writing off each chat it shows in
	guids  map[string]string
	typing map[string]*time.Timer
}

// How many of the last messages are remembered by the chat they were written in, and of the addresses by the guid of their chat
const remembered = 512

// What the server answers every call with
type answer struct {
	Status  int             `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
	Error   *struct {
		Message string `json:"error"`
	} `json:"error"`
}

// The address of a call of the server's API, with the password the server takes in place of a key
func (s *server) at(path string) string {
	join := "?"
	if strings.Contains(path, "?") {
		join = "&"
	}
	return s.base + path + join + "password=" + url.QueryEscape(s.password)
}

// Calls the server's API with a JSON body, none for nil, what it answers with read into out
func (s *server) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var got answer
	err := wire.JSON(ctx, s.client, method, s.at(path), nil, body, &got)
	return s.read(err, &got, out)
}

// What a call came to: the server's refusal in its own words and never with the password, otherwise its data read into out
func (s *server) read(err error, got *answer, out any) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok {
		json.Unmarshal([]byte(failed.Body), got)
		said := got.Message
		if got.Error != nil && got.Error.Message != "" {
			said = got.Error.Message
		}
		refused := fmt.Errorf("BlueBubbles refused it: %s", strings.TrimRight(strs.Filled(said, http.StatusText(failed.Status)), "."))
		if failed.Status == http.StatusBadRequest || failed.Status == http.StatusNotFound {
			return gateway.Refuse(refused)
		}
		return refused
	}
	if err != nil {
		return errors.New(strings.ReplaceAll(err.Error(), url.QueryEscape(s.password), "..."))
	}
	if out != nil && len(got.Data) > 0 {
		return json.Unmarshal(got.Data, out)
	}
	return nil
}

// Checks the password against the server, takes its posts on the address the settings name and tells it to post there
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	base := strings.TrimRight(strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)), "/")
	if !strings.HasPrefix(strings.ToLower(base), "http://") && !strings.HasPrefix(strings.ToLower(base), "https://") {
		base = "http://" + base
	}
	s := &server{link: link, base: base, password: cfg.GetString(bluebubblesconfig.Password), client: link.Client(0),
		receipts: cfg.GetBool(bluebubblesconfig.ReadReceipts), where: map[string]gateway.Chat{}, edited: map[string]int64{},
		guids: map[string]string{}, typing: map[string]*time.Timer{}}
	var info struct {
		Private bool `json:"private_api"`
		// Whether the helper on the Mac is connected, which a server that does not tell has
		Helper *bool `json:"helper_connected"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/server/info", nil, &info); err != nil {
		if strings.Contains(err.Error(), "Unauthorized") {
			return nil, errors.New("The BlueBubbles server does not take the password. Copy it again into Password in /settings imessage.")
		}
		return nil, fmt.Errorf("The BlueBubbles server at %s can't be reached: %w. Check Server in /settings imessage.", s.base, err)
	}
	s.private = info.Private && (info.Helper == nil || *info.Helper)
	path := strings.TrimSpace(cfg.GetString(bluebubblesconfig.WebhookPath))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, s.Posted)
	// What watches the tunnel or the proxy in front of the address asks here whether the server's posts are taken
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	var err error
	if s.address, err = link.Serve(cfg.GetString(bluebubblesconfig.WebhookListen), link.Written(bluebubblesconfig.WebhookListen),
		mux); err != nil {
		return nil, err
	}
	named := strings.TrimRight(strings.TrimSpace(cfg.GetString(bluebubblesconfig.WebhookURL)), "/")
	switch {
	case named == "" && s.address == "":
		return nil, errors.New("The BlueBubbles server has no webhook address for messages. Set Webhook port in /settings imessage, or " +
			"set Webhook there to the receiving API's address.")
	case s.address == "":
		// The address is one of the API's, which is posted to as it is written
		s.hook = named
	default:
		// An address that listens on every network of this computer is reached at this computer's own name
		local := s.address
		if host, port, err := net.SplitHostPort(s.address); err == nil && net.ParseIP(host).IsUnspecified() {
			local = net.JoinHostPort("localhost", port)
		}
		if s.hook = strs.Filled(named, "http://"+local); !strings.HasSuffix(s.hook, path) {
			s.hook += path
		}
	}
	// The server signs nothing, so the address it posts to carries the password, which each post is checked for
	s.hook += "?password=" + url.QueryEscape(s.password)
	var known []struct {
		ID  int    `json:"id"`
		URL string `json:"url"`
	}
	s.call(ctx, http.MethodGet, "/api/v1/webhook", nil, &known)
	for _, hook := range known {
		if hook.URL == s.hook {
			return s, nil
		}
	}
	if err := s.call(ctx, http.MethodPost, "/api/v1/webhook", map[string]any{"url": s.hook, "events": events}, nil); err != nil {
		return nil, fmt.Errorf("The webhook address could not be registered with the BlueBubbles server: %w. Check that the server is running.", err)
	}
	return s, nil
}

// Tells the server to stop posting here, and takes the sign of writing off the chats it shows in
func (s *server) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.mu.Lock()
	var shown []string
	for guid, timer := range s.typing {
		if timer.Stop() {
			shown = append(shown, guid)
		}
		delete(s.typing, guid)
	}
	s.mu.Unlock()
	for _, guid := range shown {
		s.call(ctx, http.MethodDelete, "/api/v1/chat/"+url.PathEscape(guid)+"/typing", nil, nil)
	}
	var known []struct {
		ID  int    `json:"id"`
		URL string `json:"url"`
	}
	if s.call(ctx, http.MethodGet, "/api/v1/webhook", nil, &known) != nil {
		return nil
	}
	for _, hook := range known {
		if hook.URL == s.hook {
			s.call(ctx, http.MethodDelete, fmt.Sprintf("/api/v1/webhook/%d", hook.ID), nil, nil)
		}
	}
	return nil
}

// A chat as the server tells of it
type chat struct {
	GUID  string `json:"guid"`
	Name  string `json:"displayName"`
	Style int    `json:"style"`
	// Address of the one person of a chat with one, which some versions of the server name otherwise
	Identifier string `json:"chatIdentifier"`
	Also       string `json:"identifier"`
}

// The chat as the host knows it, a chat of several people told apart from one user's
func (c chat) place() gateway.Chat {
	place := gateway.Chat{ID: c.GUID, Kind: gateway.Direct, Title: c.Name}
	if strings.Contains(c.GUID, groupMark) || c.Style == 43 {
		place.Kind = gateway.Group
	}
	return place
}

// Who wrote a message, by the phone number or the email address iMessage knows them by
type handle struct {
	Address string `json:"address"`
}

// A message as the server tells of it
type incoming struct {
	GUID    string `json:"guid"`
	Text    string `json:"text"`
	FromMe  bool   `json:"isFromMe"`
	Group   bool   `json:"isGroup"`
	Created int64  `json:"dateCreated"`
	// When its writer last changed it, and when its writer took it back, zero for a message neither happened to
	Edited      int64   `json:"dateEdited"`
	Retracted   int64   `json:"dateRetracted"`
	Handle      *handle `json:"handle"`
	Chats       []chat  `json:"chats"`
	Attachments []struct {
		GUID string `json:"guid"`
		Name string `json:"transferName"`
		MIME string `json:"mimeType"`
		Size int64  `json:"totalBytes"`
		UTI  string `json:"uti"`
	} `json:"attachments"`
	// A tapback or a sticker names the message it is put on, and is no message to answer. A tapback says which it is, as a number
	// or as its name
	Associated string `json:"associatedMessageGuid"`
	Kind       any    `json:"associatedMessageType"`
	Reply      string `json:"threadOriginatorGuid"`
}

// Tapbacks by the names and the numbers the server gives them, a number in the three thousands or a name after a dash being one taken
// off, as the emoji that stand for them
var marks = map[string]string{"love": "❤", "like": "👍", "dislike": "👎", "laugh": "😂", "emphasize": "‼", "question": "❓",
	"2000": "❤", "2001": "👍", "2002": "👎", "2003": "😂", "2004": "‼", "2005": "❓"}

// The emoji of a tapback and whether it was taken off, empty for a mark on a message that is no tapback
func tapped(kind any) (string, bool) {
	var name string
	switch kind := kind.(type) {
	case string:
		name = strings.ToLower(strings.TrimSpace(kind))
	case float64:
		name = strconv.Itoa(int(kind))
	}
	removed := strings.HasPrefix(name, "-")
	name = strings.TrimPrefix(name, "-")
	if number, err := strconv.Atoi(name); err == nil && number >= 3000 && number <= 3005 {
		name, removed = strconv.Itoa(number-1000), true
	}
	return marks[name], removed
}

// The first of the values that is text with something in it, trimmed
func first(values ...any) string {
	for _, value := range values {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// Whether a value of a post says yes, as a boolean, a number or text
func yes(value any) bool {
	switch value := value.(type) {
	case bool:
		return value
	case float64:
		return value != 0
	case string:
		return strings.EqualFold(value, "true") || value == "1"
	}
	return false
}

// What a post of the server says happened: its kind and the message it tells of, read from JSON or, as some versions of the server
// post, from a form whose payload, data or message field holds the JSON. The message is the data, the first message of a list of
// them, or the message field, and the names some versions give its fields stand in for those that are missing
func posted(raw []byte) (string, incoming, bool) {
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		form, err := url.ParseQuery(string(raw))
		if err != nil {
			return "", incoming{}, false
		}
		held := first(form.Get("payload"), form.Get("data"), form.Get("message"))
		if held == "" || json.Unmarshal([]byte(held), &payload) != nil {
			return "", incoming{}, false
		}
	}
	record := payload
	switch data := payload["data"].(type) {
	case map[string]any:
		record = data
	case []any:
		if len(data) > 0 {
			if one, ok := data[0].(map[string]any); ok && len(one) > 0 {
				record = one
			}
		}
	default:
		if message, ok := payload["message"].(map[string]any); ok {
			record = message
		}
	}
	var m incoming
	if data, err := json.Marshal(record); err == nil {
		json.Unmarshal(data, &m)
	}
	m.GUID = strs.Filled(m.GUID, first(record["messageGuid"], record["id"]))
	if m.Text == "" {
		m.Text = first(record["message"], record["body"])
	}
	m.FromMe = m.FromMe || yes(record["fromMe"]) || yes(record["is_from_me"])
	identifier := first(record["chatIdentifier"], record["identifier"], payload["chatIdentifier"], payload["identifier"])
	if len(m.Chats) == 0 || m.Chats[0].GUID == "" {
		if guid := first(record["chatGuid"], payload["chatGuid"], record["chat_guid"], payload["chat_guid"], identifier); guid != "" {
			m.Chats = []chat{{GUID: guid}}
		}
	}
	if m.Handle == nil || m.Handle.Address == "" {
		if sender := first(record["sender"], record["from"], record["address"], identifier); sender != "" {
			m.Handle = &handle{Address: sender}
		}
	}
	return first(payload["type"], payload["event"]), m, true
}

// Whether a post carries the password, in the address it was posted to as the server is told to, or in a header of the post
func (s *server) let(r *http.Request) bool {
	query := r.URL.Query()
	given := first(query.Get("password"), query.Get("guid"), r.Header.Get("X-Password"), r.Header.Get("X-Guid"),
		r.Header.Get("X-Bluebubbles-Guid"))
	return given != "" && subtle.ConstantTimeCompare([]byte(given), []byte(s.password)) == 1
}

// Takes one post of the server, which must carry the password
func (s *server) Posted(w http.ResponseWriter, r *http.Request) {
	if !s.let(r) {
		http.Error(w, "The password is wrong.", http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil {
		http.Error(w, "The post can't be read.", http.StatusBadRequest)
		return
	}
	kind, m, ok := posted(raw)
	if !ok {
		http.Error(w, "That is not a BlueBubbles post.", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	switch kind {
	case "new-message", "message", "":
		s.arrived(m, false)
	case "updated-message":
		// A message is told of again once it was delivered or read, which changes nothing, and once its writer changed it or took it
		// back
		switch {
		case m.Retracted != 0:
			if place, ok := s.placed(m); ok && !m.FromMe && m.GUID != "" {
				s.link.Receive(gateway.Message{ID: m.GUID, Chat: place, Withdrawn: true})
			}
		case m.Edited != 0:
			s.mu.Lock()
			told := s.edited[m.GUID] == m.Edited
			s.mu.Unlock()
			if !told {
				s.arrived(m, true)
			}
		}
	}
}

// The chat a message was written in: the one it names, otherwise the one it was first told of in
func (s *server) placed(m incoming) (gateway.Chat, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(m.Chats) == 0 {
		place, known := s.where[m.GUID]
		return place, known
	}
	place := m.Chats[0].place()
	if m.Group {
		place.Kind = gateway.Group
	}
	if m.GUID != "" {
		if _, known := s.where[m.GUID]; !known {
			if s.recent = append(s.recent, m.GUID); len(s.recent) > remembered {
				delete(s.where, s.recent[0])
				delete(s.edited, s.recent[0])
				s.recent = s.recent[1:]
			}
		}
		s.where[m.GUID] = place
	}
	return place, true
}

// Hands a message people wrote to the host: the user's own are left out, a tapback is handed on as the reaction it is, and a sticker
// put on a message is left out. A message of a chat of several people calls the agent where it names icebath. Edited says its writer
// changed it since it was first handed over. The chat is marked read on the Mac where the profile asks for it
func (s *server) arrived(m incoming, edited bool) {
	if m.FromMe || m.Handle == nil || m.Handle.Address == "" {
		return
	}
	place, ok := s.placed(m)
	if !ok {
		return
	}
	if m.Associated != "" {
		// The message a tapback is on is named with a mark of the part of it before the guid, as p:0/ or bp:
		target := m.Associated
		if at := strings.LastIndexAny(target, "/:"); at >= 0 {
			target = target[at+1:]
		}
		if emoji, removed := tapped(m.Kind); emoji != "" && target != "" && !edited {
			s.link.Receive(gateway.Message{Chat: place, From: gateway.Person{ID: m.Handle.Address, Name: m.Handle.Address},
				Reaction: &gateway.Reaction{Message: target, Emoji: emoji, Removed: removed}})
		}
		return
	}
	if edited {
		s.mu.Lock()
		s.edited[m.GUID] = m.Edited
		s.mu.Unlock()
	}
	sender := m.Handle.Address
	out := gateway.Message{ID: m.GUID, Chat: place, From: gateway.Person{ID: sender, Name: sender}, Mentioned: place.Kind == gateway.Direct,
		Edited: edited}
	if m.Created > 0 {
		out.Time = time.UnixMilli(m.Created)
	}
	// A file stands in the text as one placeholder character
	out.Text = strings.TrimSpace(strings.ReplaceAll(strings.TrimSpace(m.Text), "￼", ""))
	if place.Kind == gateway.Group {
		if at := wake.FindStringIndex(out.Text); at != nil {
			out.Mentioned = true
			// A call that starts the message is no part of what it asks, unless it is all of it
			if strings.TrimSpace(out.Text[:at[0]]) == "" {
				if rest := strings.TrimLeft(out.Text[at[1]:], " ,:-"); rest != "" {
					out.Text = rest
				}
			}
		}
	}
	if m.Reply != "" {
		out.Reply = &gateway.Quote{ID: m.Reply}
	}
	for _, a := range m.Attachments {
		kind := gateway.KindOf(a.Name)
		switch family, _, _ := strings.Cut(a.MIME, "/"); {
		case a.UTI == "com.apple.coreaudio-format":
			kind = gateway.Voice
		case kind != gateway.Document:
		case family == "image":
			kind = gateway.Image
		case family == "audio":
			kind = gateway.Audio
		case family == "video":
			kind = gateway.Video
		}
		out.Files = append(out.Files, gateway.File{Kind: kind, ID: a.GUID, Name: a.Name, MIME: a.MIME, Size: a.Size})
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	s.link.Receive(out)
	if s.receipts && s.private && !edited {
		go func() {
			ctx, cancel := context.WithTimeout(s.link.Context(), callLimit)
			defer cancel()
			if err := s.call(ctx, http.MethodPost, "/api/v1/chat/"+url.PathEscape(place.ID)+"/read", nil, nil); err != nil {
				s.link.Log().Debug().Err(err).Msg("A chat could not be marked as read")
			}
		}()
	}
}

// Reads the bytes of a file a user sent
func (s *server) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, s.at("/api/v1/attachment/"+url.PathEscape(file.ID)+"/download"), nil)
	if err != nil {
		return nil, err
	}
	response, err := s.client.Do(request)
	if err != nil {
		return nil, s.read(err, &answer{}, nil)
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, fmt.Errorf("The BlueBubbles server answered %s for the file.", response.Status)
	}
	return response.Body, nil
}

// method returns the server's send method: its private API helper when the helper is running, because only the helper can reply to a
// specific message, otherwise AppleScript.
func (s *server) method() string {
	if s.private {
		return "private-api"
	}
	return "apple-script"
}

// The guid of the chat a target names: a guid as it is, otherwise the chat whose address is the target, which the server is asked for once
// and which is remembered. Empty when the server has no chat with the address
func (s *server) guid(ctx context.Context, target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" || strings.Contains(target, ";") {
		return target, nil
	}
	s.mu.Lock()
	known, ok := s.guids[target]
	s.mu.Unlock()
	if ok {
		return known, nil
	}
	var found []chat
	if err := s.call(ctx, http.MethodPost, "/api/v1/chat/query", map[string]any{"limit": 1000, "offset": 0}, &found); err != nil {
		return "", err
	}
	for _, c := range found {
		if c.GUID != "" && (c.Identifier == target || c.Also == target) {
			s.remember(target, c.GUID)
			return c.GUID, nil
		}
	}
	return "", nil
}

// Remembers the guid of the chat with an address
func (s *server) remember(target, guid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.guids) >= remembered {
		clear(s.guids)
	}
	s.guids[target] = guid
}

// A blank line between paragraphs, where a reply is cut into bubbles
var paragraphs = regexp.MustCompile(`\n[ \t]*\n\s*`)

// Sends the message into the chat: each paragraph of its text as a bubble of its own, each answering the message it names where the
// server can, then each file as an attachment. An address no chat is with yet gets a chat, which only a server that runs its helper
// starts, with the first bubble
func (s *server) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	guid, err := s.guid(ctx, place.ID)
	if err != nil {
		return sent, err
	}
	address := strings.Contains(place.ID, "@") || strings.HasPrefix(place.ID, "+")
	if guid == "" && (!s.private || !address || strings.TrimSpace(out.Text) == "") {
		return sent, gateway.Refuse(fmt.Errorf("BlueBubbles has no chat with %s. Write to it from the Mac first, or turn on the Private API "+
			"of the BlueBubbles server so a chat can be started.", place.ID))
	}
	took := func(data json.RawMessage) {
		var m struct {
			GUID string `json:"guid"`
		}
		if json.Unmarshal(data, &m) == nil && m.GUID != "" {
			sent.IDs = append(sent.IDs, m.GUID)
		}
	}
	for _, bubble := range paragraphs.Split(strings.TrimSpace(out.Text), -1) {
		if bubble = strings.TrimSpace(bubble); bubble == "" {
			continue
		}
		if guid == "" {
			var started chat
			if err := s.call(ctx, http.MethodPost, "/api/v1/chat/new", map[string]any{"addresses": []string{place.ID}, "message": bubble,
				"tempGuid": "temp-" + strs.Random(12)}, &started); err != nil {
				return sent, err
			}
			if guid = strs.Filled(started.GUID, place.ID); started.GUID != "" {
				s.remember(place.ID, started.GUID)
			}
			continue
		}
		body := map[string]any{"chatGuid": guid, "tempGuid": "temp-" + strs.Random(12), "message": bubble, "method": s.method()}
		if out.Reply != "" && s.private {
			body["selectedMessageGuid"] = out.Reply
			body["partIndex"] = 0
		}
		var data json.RawMessage
		if err := s.call(ctx, http.MethodPost, "/api/v1/message/text", body, &data); err != nil {
			return sent, err
		}
		took(data)
	}
	for _, file := range out.Files {
		data, err := s.attach(ctx, guid, file)
		if err != nil {
			return sent, err
		}
		took(data)
	}
	return sent, nil
}

// Sends one file into the chat of the guid
func (s *server) attach(ctx context.Context, guid string, file gateway.File) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, uploadLimit)
	defer cancel()
	body, _, err := s.link.Open(ctx, file)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	fields := map[string]string{"chatGuid": guid, "tempGuid": "temp-" + strs.Random(12), "name": name, "method": s.method()}
	if file.Kind == gateway.Voice && s.private {
		fields["isAudioMessage"] = "true"
	}
	var got answer
	err = wire.Form(ctx, s.client, s.at("/api/v1/message/attachment"), nil, fields,
		[]wire.Part{{Field: "attachment", Name: name, Type: file.MIME, Body: body}}, &got)
	var data json.RawMessage
	return data, s.read(err, &got, &data)
}

// Shows that an answer is being written, which only a server that runs its helper can, until a few seconds after it was last asked for
func (s *server) Typing(ctx context.Context, place gateway.Chat) error {
	if !s.private {
		return nil
	}
	guid, err := s.guid(ctx, place.ID)
	if err != nil || guid == "" {
		return err
	}
	if err := s.call(ctx, http.MethodPost, "/api/v1/chat/"+url.PathEscape(guid)+"/typing", nil, nil); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if timer, ok := s.typing[guid]; ok {
		timer.Reset(typingShown)
		return nil
	}
	s.typing[guid] = time.AfterFunc(typingShown, func() {
		s.mu.Lock()
		delete(s.typing, guid)
		s.mu.Unlock()
		ctx, cancel := context.WithTimeout(s.link.Context(), callLimit)
		defer cancel()
		s.call(ctx, http.MethodDelete, "/api/v1/chat/"+url.PathEscape(guid)+"/typing", nil, nil)
	})
	return nil
}

// React puts a tapback on a message, for an emoji with a matching iMessage tapback, on a server that runs its helper.
func (s *server) React(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return s.tapback(ctx, place, id, emoji, "")
}

// Takes a tapback off a message
func (s *server) Unreact(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return s.tapback(ctx, place, id, emoji, "-")
}

// The emoji iMessage marks a message with: its six tapbacks, so a prompt names and sets no other
func (s *server) Marks() []string {
	return []string{"❤", "👍", "👎", "😂", "‼", "❓"}
}

// Sends the tapback of the emoji to the message, or takes it off for a removal mark
func (s *server) tapback(ctx context.Context, place gateway.Chat, id, emoji, removal string) error {
	kind, ok := tapbacks[strings.ToLower(strings.ReplaceAll(strings.TrimSpace(emoji), string(rune(0xfe0f)), ""))]
	switch {
	case !s.private:
		return gateway.Refuse(errors.New("iMessage reactions need the BlueBubbles Private API turned on."))
	case !ok:
		return gateway.Refuse(fmt.Errorf("iMessage marks a message with one of six tapbacks, and %s is none of them: ❤️ 👍 👎 😂 ‼️ ❓.", emoji))
	}
	guid, err := s.guid(ctx, place.ID)
	if err != nil {
		return err
	}
	if guid == "" {
		return gateway.Refuse(fmt.Errorf("BlueBubbles has no chat with %s.", place.ID))
	}
	return s.call(ctx, http.MethodPost, "/api/v1/message/react", map[string]any{"chatGuid": guid, "selectedMessageGuid": id,
		"reaction": removal + kind, "partIndex": 0}, nil)
}

// What the server knows of a chat: its name, and whether it is of several people
func (s *server) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	guid, err := s.guid(ctx, id)
	if err != nil {
		return gateway.Chat{}, err
	}
	if guid == "" {
		return gateway.Chat{ID: id, Kind: gateway.Direct, Title: id}, nil
	}
	var found chat
	if err := s.call(ctx, http.MethodGet, "/api/v1/chat/"+url.PathEscape(guid)+"?with=participants", nil, &found); err != nil {
		return gateway.Chat{}, err
	}
	place := chat{GUID: guid, Name: strs.Filled(found.Name, found.Identifier, found.Also, id), Style: found.Style}.place()
	return place, nil
}

// The chats the server knows, newest first
func (s *server) Chats(ctx context.Context) ([]gateway.Chat, error) {
	var found []chat
	if err := s.call(ctx, http.MethodPost, "/api/v1/chat/query", map[string]any{"limit": 200, "offset": 0, "sort": "lastmessage"}, &found); err != nil {
		return nil, err
	}
	out := make([]gateway.Chat, 0, len(found))
	for _, c := range found {
		out = append(out, c.place())
	}
	return out, nil
}
