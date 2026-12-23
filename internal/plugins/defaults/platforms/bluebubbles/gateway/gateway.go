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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	bluebubblesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/bluebubbles/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit is the maximum characters per iMessage before BlueBubbles collapses it; longer replies are split.
const messageLimit = 4000

// API request and file upload timeouts.
const (
	callLimit   = 30 * time.Second
	uploadLimit = 5 * time.Minute
)

// typingShown is the duration after which the typing indicator is cleared unless refreshed.
const typingShown = 6 * time.Second

// maxPost caps incoming BlueBubbles webhook request bodies: events are small JSON or form payloads, and attachments come through the
// REST API.
const maxPost = 1 << 20

// events lists the BlueBubbles webhook event types subscribed to.
var events = []string{"new-message", "updated-message"}

// tapbacks returns the map from emoji and tapback names to BlueBubbles reaction names.
var tapbacks = sync.OnceValue(func() map[string]string {
	return map[string]string{"❤": "love", "👍": "like", "✅": "like", "👎": "dislike", "😂": "laugh", "‼": "emphasize", "❗": "emphasize",
		"👀": "emphasize", "❓": "question", "love": "love", "like": "like", "dislike": "dislike", "laugh": "laugh", "emphasize": "emphasize",
		"question": "question"}
})

// groupMark appears in BlueBubbles group chat GUIDs (individual chats use ";-;").
const groupMark = ";+;"

const hint = "You are on iMessage, in plain text: no Markdown, because its markup would show literally. Keep replies short and " +
	"conversational, like texts. Put a blank line between separate thoughts: each block becomes its own bubble, so write one idea " +
	"per bubble in one to three sentences. Give the short version first and offer to say more. Write links as bare addresses, which " +
	"iMessage turns into links. To send a file, put MEDIA:/absolute/path on its own line: images show as photos and other " +
	"files arrive as attachments."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:   bluebubblesconfig.Name,
		IDFree: true,
		Title:  "iMessage",
		About:  "Messages through a BlueBubbles server on your Mac",
		Limit:  messageLimit,
		Render: func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Hint:   hint,
		Access: bluebubblesconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)) != "" && strings.TrimSpace(cfg.GetString(bluebubblesconfig.Password)) != ""
		},
		Connect: connect,
	})
}

// server represents a connected BlueBubbles server instance.
type server struct {
	link           *gateway.Link
	base, password string
	client         *http.Client
	// Whether the Private API helper is active (required for typing indicators, reactions, new chats, and threaded replies).
	private bool
	// Whether to send read receipts for incoming messages.
	receipts bool
	// Mention patterns that name the bot in a group chat, since iMessage has no bot mention of its own.
	words []*regexp.Regexp
	// Bound webhook listener address and registered callback URL.
	address, hook string

	mu sync.Mutex
	// Recent message-to-chat mappings and edited timestamps to deduplicate update webhooks.
	where  map[string]gateway.Chat
	edited map[string]int64
	recent []string
	// Cached chat GUIDs by contact address, and active typing stop timers per chat.
	guids  map[string]string
	typing map[string]*time.Timer
}

// remembered caps the number of cached message GUIDs and chat GUID lookups.
const remembered = 512

// errUnauthorized marks a BlueBubbles API call the server refused because the password is wrong.
var errUnauthorized = errors.New("the BlueBubbles server rejected the password")

// answer is the standard BlueBubbles API response envelope.
type answer struct {
	Status  int             `json:"status"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
	Error   *struct {
		Message string `json:"error"`
	} `json:"error"`
}

// at appends the server password query parameter to path.
func (s *server) at(path string) string {
	join := "?"
	if strings.Contains(path, "?") {
		join = "&"
	}
	return s.base + path + join + "password=" + url.QueryEscape(s.password)
}

// call performs a JSON request to the BlueBubbles API and decodes its data field into out.
func (s *server) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var got answer
	err := wire.JSON(ctx, s.client, method, s.at(path), nil, body, &got)
	return s.read(err, &got, out)
}

// rejection is a BlueBubbles API error with the HTTP status it came with, carrying the server's words but never the request address,
// which holds the password.
type rejection struct {
	status int
	said   string
}

func (r *rejection) Error() string { return "BlueBubbles error: " + r.said }

// read translates BlueBubbles API errors without leaking the password and unmarshals got.Data into out.
func (s *server) read(err error, got *answer, out any) error {
	if failed, ok := errors.AsType[*wire.Error](err); ok {
		json.Unmarshal([]byte(failed.Body), got)
		said := got.Message
		if got.Error != nil && got.Error.Message != "" {
			said = got.Error.Message
		}
		refused := &rejection{status: failed.Status, said: strings.TrimRight(strs.Filled(said, http.StatusText(failed.Status)), ".")}
		if failed.Status == http.StatusUnauthorized {
			return fmt.Errorf("%w: %w", errUnauthorized, refused)
		}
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

// connect verifies BlueBubbles server credentials, starts the webhook listener, and registers the webhook.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	base := strings.TrimRight(strings.TrimSpace(cfg.GetString(bluebubblesconfig.ServerURL)), "/")
	if !strings.HasPrefix(strings.ToLower(base), "http://") && !strings.HasPrefix(strings.ToLower(base), "https://") {
		base = "http://" + base
	}
	s := &server{link: link, base: base, password: cfg.GetString(bluebubblesconfig.Password), client: link.Client(0),
		receipts: cfg.GetBool(bluebubblesconfig.ReadReceipts), where: map[string]gateway.Chat{}, edited: map[string]int64{},
		guids: map[string]string{}, typing: map[string]*time.Timer{}}
	// A password of only spaces is no password: it would authenticate a webhook that sends spaces.
	if strings.TrimSpace(s.password) == "" {
		return nil, errors.New("BlueBubbles has no password. Copy it from BlueBubbles Server > Settings > API into Password under /settings imessage.")
	}
	for _, pattern := range cfg.GetStringSlice(accessconfig.Of(bluebubblesconfig.Key, accessconfig.MentionWords)) {
		if word, err := regexp.Compile("(?i)" + pattern); err == nil {
			s.words = append(s.words, word)
		}
	}
	var info struct {
		Private bool `json:"private_api"`
		// Assume helper is connected if older server omits helper_connected.
		Helper *bool `json:"helper_connected"`
	}
	if err := s.call(ctx, http.MethodGet, "/api/v1/server/info", nil, &info); err != nil {
		if errors.Is(err, errUnauthorized) {
			return nil, errors.New("The BlueBubbles server rejected the password. Re-enter it in Password under /settings imessage.")
		}
		return nil, fmt.Errorf("Cannot reach BlueBubbles server at %s: %w. Check Server in /settings imessage.", s.base, err)
	}
	s.private = info.Private && (info.Helper == nil || *info.Helper)
	path := strings.TrimSpace(cfg.GetString(bluebubblesconfig.WebhookPath))
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	mux := http.NewServeMux()
	mux.HandleFunc(path, s.Posted)
	// Health endpoint for external tunnels or reverse proxies.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "ok") })
	named := strings.TrimRight(strings.TrimSpace(cfg.GetString(bluebubblesconfig.WebhookURL)), "/")
	// Without a listener of its own, or when another profile already holds its address, the webhook is served on the shared webhook
	// listener under /p/<profile>/, and the server is told that address.
	shared := ""
	address, err := link.Serve(cfg.GetString(bluebubblesconfig.WebhookListen), link.Written(bluebubblesconfig.WebhookListen), mux)
	switch {
	case err != nil:
		if shared = link.Publish(mux); shared == "" || named != "" {
			return nil, err
		}
		link.Tell(fmt.Sprintf("%v. iMessage webhooks are served on the shared webhook listener instead, at the address /platforms shows.",
			strings.TrimRight(err.Error(), ".")))
	case address == "":
		shared = link.Publish(mux)
	}
	s.address = address
	switch {
	case named == "" && s.address == "" && shared != "":
		s.hook = shared + path
	case named == "" && s.address == "":
		return nil, errors.New("BlueBubbles has no webhook address configured. Set Webhook listener or Webhook URL in /settings imessage, " +
			"or enable Webhooks to serve it on the shared webhook listener.")
	case s.address == "":
		// External API URL used directly without a local listener.
		s.hook = named
	default:
		// Map unspecified bind addresses (e.g. 0.0.0.0) to localhost for local webhook callbacks.
		local := s.address
		if host, port, err := net.SplitHostPort(s.address); err == nil && net.ParseIP(host).IsUnspecified() {
			local = net.JoinHostPort("localhost", port)
		}
		if s.hook = strs.Filled(named, "http://"+local); !strings.HasSuffix(s.hook, path) {
			s.hook += path
		}
	}
	// The address is reported without the password the server is given with it.
	link.Served(s.hook)
	// Authenticate incoming webhook requests via password query parameter.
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
		return nil, fmt.Errorf("Failed to register BlueBubbles webhook: %w. Ensure the server is running.", err)
	}
	return s, nil
}

// Close clears active typing indicators and unregisters the webhook.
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

// chat represents a BlueBubbles chat metadata object.
type chat struct {
	GUID  string `json:"guid"`
	Name  string `json:"displayName"`
	Style int    `json:"style"`
	// Direct-chat identifier across BlueBubbles versions.
	Identifier string `json:"chatIdentifier"`
	Also       string `json:"identifier"`
}

// place converts c into a gateway.Chat, distinguishing group chats from DMs.
func (c chat) place() gateway.Chat {
	place := gateway.Chat{ID: c.GUID, Kind: gateway.Direct, Title: c.Name}
	if strings.Contains(c.GUID, groupMark) || c.Style == 43 {
		place.Kind = gateway.Group
	}
	return place
}

// handle identifies an iMessage sender by phone number or email address.
type handle struct {
	Address string `json:"address"`
}

// incoming represents a BlueBubbles message webhook payload.
type incoming struct {
	GUID    string `json:"guid"`
	Text    string `json:"text"`
	FromMe  bool   `json:"isFromMe"`
	Group   bool   `json:"isGroup"`
	Created int64  `json:"dateCreated"`
	// Edit and retraction timestamps (0 if unchanged).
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
	// Target message GUID and reaction type for tapbacks or stickers.
	Associated string `json:"associatedMessageGuid"`
	Kind       any    `json:"associatedMessageType"`
	Reply      string `json:"threadOriginatorGuid"`
}

// marks returns the map from tapback names and numeric IDs (2000-2005) to their emoji; 3000-3005 or "-" prefixes indicate removal.
var marks = sync.OnceValue(func() map[string]string {
	return map[string]string{"love": "❤", "like": "👍", "dislike": "👎", "laugh": "😂", "emphasize": "‼", "question": "❓",
		"2000": "❤", "2001": "👍", "2002": "👎", "2003": "😂", "2004": "‼", "2005": "❓"}
})

// tapped parses a tapback kind into its emoji and whether it was removed.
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
	return marks()[name], removed
}

// first returns the first non-empty trimmed string in values.
func first(values ...any) string {
	for _, value := range values {
		if text, ok := value.(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return ""
}

// yes parses a flexible boolean webhook value.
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

// posted decodes a JSON or form-encoded BlueBubbles webhook payload into its event type and normalized message.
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

// let validates the webhook password from query parameters or headers.
func (s *server) let(r *http.Request) bool {
	query := r.URL.Query()
	given := first(query.Get("password"), query.Get("guid"), r.Header.Get("X-Password"), r.Header.Get("X-Guid"),
		r.Header.Get("X-Bluebubbles-Guid"))
	return given != "" && subtle.ConstantTimeCompare([]byte(given), []byte(s.password)) == 1
}

// Posted handles incoming BlueBubbles webhook HTTP requests.
func (s *server) Posted(w http.ResponseWriter, r *http.Request) {
	if !s.let(r) {
		http.Error(w, "Invalid password.", http.StatusUnauthorized)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil {
		http.Error(w, "Failed to read request body.", http.StatusBadRequest)
		return
	}
	kind, m, ok := posted(raw)
	if !ok {
		http.Error(w, "Invalid BlueBubbles webhook payload.", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	switch kind {
	case "new-message", "message", "":
		s.arrived(m, false)
	case "updated-message":
		// Ignore delivery/read status updates; forward only edits and retractions.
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

// mention returns the position of the first mention pattern match in text, or nil when no pattern names the bot.
func (s *server) mention(text string) []int {
	var found []int
	for _, word := range s.words {
		if at := word.FindStringIndex(text); at != nil && (found == nil || at[0] < found[0]) {
			found = at
		}
	}
	return found
}

// placed resolves the gateway.Chat for m, caching by message GUID for updates without chat metadata.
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

// arrived forwards inbound messages, edits, and tapbacks to the gateway link, skipping outgoing messages and stickers.
func (s *server) arrived(m incoming, edited bool) {
	if m.FromMe || m.Handle == nil || m.Handle.Address == "" {
		return
	}
	place, ok := s.placed(m)
	if !ok {
		return
	}
	if m.Associated != "" {
		// Strip part prefixes (e.g. p:0/ or bp:) from the associated message GUID.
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
	// Strip iMessage object replacement character placeholder for attachments.
	out.Text = strings.TrimSpace(strings.ReplaceAll(strings.TrimSpace(m.Text), "\ufffc", ""))
	if place.Kind == gateway.Group {
		if at := s.mention(out.Text); at != nil {
			out.Mentioned = true
			// Strip leading bot wake phrase when followed by message content.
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
	// BlueBubbles runs on the owner's own Apple ID, so a read receipt to a sender the access rules refuse would come from the owner.
	if s.receipts && s.private && !edited && s.link.Lets(place, out.From) {
		go func() {
			ctx, cancel := context.WithTimeout(s.link.Context(), callLimit)
			defer cancel()
			if err := s.call(ctx, http.MethodPost, "/api/v1/chat/"+url.PathEscape(place.ID)+"/read", nil, nil); err != nil {
				s.link.Log().Debug().Err(err).Msg("Failed to mark BlueBubbles chat as read")
			}
		}()
	}
}

// Fetch downloads an iMessage attachment from the BlueBubbles server.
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
		return nil, fmt.Errorf("BlueBubbles returned %s for attachment download.", response.Status)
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

// guid resolves target to a BlueBubbles chat GUID, querying and caching contact lookups as needed.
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

// remember caches a contact-to-GUID mapping, clearing the cache when full.
func (s *server) remember(target, guid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.guids) >= remembered {
		clear(s.guids)
	}
	s.guids[target] = guid
}

// paragraphs splits replies on blank lines into separate message bubbles.
var paragraphs = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\n[ \t]*\n\s*`) })

// Send delivers text paragraphs as separate message bubbles followed by attachments, creating new chats when Private API is enabled.
func (s *server) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	var sent gateway.Sent
	guid, err := s.guid(ctx, place.ID)
	if err != nil {
		return sent, err
	}
	address := strings.Contains(place.ID, "@") || strings.HasPrefix(place.ID, "+")
	if guid == "" && (!s.private || !address || strings.TrimSpace(out.Text) == "") {
		return sent, gateway.Refuse(fmt.Errorf("BlueBubbles has no chat for %s. Send a message from the Mac first, or enable the BlueBubbles "+
			"Private API to start new chats.", place.ID))
	}
	took := func(data json.RawMessage) {
		var m struct {
			GUID string `json:"guid"`
		}
		if json.Unmarshal(data, &m) == nil && m.GUID != "" {
			sent.IDs = append(sent.IDs, m.GUID)
		}
	}
	for _, bubble := range paragraphs().Split(strings.TrimSpace(out.Text), -1) {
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
			// The server not knowing the chat a plain message goes to means the chat is lost for good, so scheduled deliveries stop
			// trying it until it is reached again.
			if refused, ok := errors.AsType[*rejection](err); ok && refused.status == http.StatusNotFound && out.Reply == "" {
				return sent, gateway.RefuseGone(refused)
			}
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

// attach uploads a file attachment to guid.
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

// Typing triggers the iMessage typing indicator when Private API is enabled and auto-stops after typingShown.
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

// Unreact removes a tapback from a message.
func (s *server) Unreact(ctx context.Context, place gateway.Chat, id, emoji string) error {
	return s.tapback(ctx, place, id, emoji, "-")
}

// Marks returns the six supported iMessage tapback emojis.
func (s *server) Marks() []string {
	return []string{"❤", "👍", "👎", "😂", "‼", "❓"}
}

// tapback adds or removes an iMessage tapback reaction via the BlueBubbles Private API.
func (s *server) tapback(ctx context.Context, place gateway.Chat, id, emoji, removal string) error {
	kind, ok := tapbacks()[strings.ToLower(strings.ReplaceAll(strings.TrimSpace(emoji), string(rune(0xfe0f)), ""))]
	switch {
	case !s.private:
		return gateway.Refuse(errors.New("iMessage reactions require the BlueBubbles Private API to be enabled."))
	case !ok:
		return gateway.Refuse(fmt.Errorf("iMessage only supports six tapbacks (❤️ 👍 👎 😂 ‼️ ❓); %s is unsupported.", emoji))
	}
	guid, err := s.guid(ctx, place.ID)
	if err != nil {
		return err
	}
	if guid == "" {
		return gateway.Refuse(fmt.Errorf("BlueBubbles has no chat for %s.", place.ID))
	}
	return s.call(ctx, http.MethodPost, "/api/v1/message/react", map[string]any{"chatGuid": guid, "selectedMessageGuid": id,
		"reaction": removal + kind, "partIndex": 0}, nil)
}

// Describe returns chat metadata from the BlueBubbles server.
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

// Chats lists recent BlueBubbles chats ordered by last message.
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

// Confidential reports that a direct chat here reaches only the person in it (a one-to-one iMessage chat; group chats arrive as group chats), so /login may post a sign-in link and code
// there.
func (s *server) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
