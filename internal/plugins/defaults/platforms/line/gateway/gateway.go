package gateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	"github.com/lotekrelay/icebath/v2/internal/gateway/wire"
	lineconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/line/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// LINE Messaging API limits: 5,000 characters per text message, 5 messages per request, and 13 quick reply items.
// Longer replies are split into multiple messages by the gateway.
const (
	messageLimit = 5000
	mostMessages = 5
	mostChoices  = 13
)

// LINE field length limits truncated with "...".
const (
	labelLimit   = 20
	displayLimit = 300
	altLimit     = 400
	templateText = 160
)

// Maximum attachment sizes supported by LINE for images and audio/video.
const (
	pictureLimit = 10 << 20
	playedLimit  = 200 << 20
)

// Timeout for LINE Messaging API requests.
const callLimit = 30 * time.Second

// Maximum incoming webhook request body size.
const maxPost = 4 << 20

// Safety margin under LINE's 1-minute reply token expiration.
const replyFor = 50 * time.Second

// Retention lifetimes for served reply attachments and cached display names.
const (
	servedFor = 30 * time.Minute
	knownFor  = time.Hour
)

// Retention lifetime for delayed-reply retrieval state.
const slowKept = 24 * time.Hour

// URL path prefix under which reply attachments are served.
const mediaPath = "/line/media/"

// Postback action identifier used by slow-reply retrieval buttons.
const fetchAction = "show_response"

// 1x1 transparent PNG used as the required preview image for outgoing video messages.
var preview = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x00, 0x05, 0x00, 0x01, 0x00, 0x37, 0x7a, 0x7f, 0xf2, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
	0x44, 0xae, 0x42, 0x60, 0x82,
}

const hint = "You are on LINE, using plain text (do not use Markdown, as markup renders literally). Keep replies short and " +
	"conversational. To send a file, put MEDIA:/absolute/path on its own line: images, audio, and video render inline when a public " +
	"URL is configured; other files are sent as links."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         lineconfig.Name,
		Title:        "LINE",
		About:        "Your LINE official account",
		VoiceFormat:  "m4a",
		Limit:        messageLimit,
		Measure:      markup.UTF16,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Plain) },
		Buttons:      true,
		MostButtons:  mostChoices,
		LongestLabel: labelLimit,
		Hint:         hint,
		Access:       lineconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(lineconfig.AccessToken)) != "" && strings.TrimSpace(cfg.GetString(lineconfig.Secret)) != ""
		},
		Connect: connect,
	})
}

// account manages a LINE Official Account connection.
type account struct {
	link                              *gateway.Link
	base, data, token, secret, public string
	client                            *http.Client
	// Bot user ID, display name, and local webhook listen address.
	id, name, address string
	// External URL prefix on the shared webhook listener when the webhook is served there instead of on a listener of its own.
	shared string
	// Slow-reply button delay (0 disables) and customizable button copy.
	wait                                            time.Duration
	pending, label, delivered, interrupted, expired string

	mu sync.Mutex
	// Latest free reply token per chat.
	replies map[string]reply
	// Temporary reply media files keyed by URL token.
	served map[string]string
	names  map[string]known
	// Delayed replies keyed by request ID, and active request ID per chat.
	slow    map[string]*slow
	waiting map[string]string
}

type reply struct {
	token string
	// Arrival timestamp and reply token expiration deadline.
	at, until time.Time
}

type known struct {
	name string
	at   time.Time
}

// slow buffers a delayed reply so a free postback reply token can fetch it later.
type slow struct {
	// Formatted LINE messages; nil while still generating.
	messages []map[string]any
	// Flags tracking run termination or button delivery.
	stopped, given bool
	at             time.Time
}

// connect verifies credentials and starts the LINE webhook and media server.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	a := &account{link: link, base: strings.TrimRight(cfg.GetString(lineconfig.BaseURL), "/"),
		data:  strings.TrimRight(cfg.GetString(lineconfig.DataURL), "/"),
		token: strings.TrimSpace(cfg.GetString(lineconfig.AccessToken)), secret: strings.TrimSpace(cfg.GetString(lineconfig.Secret)),
		public: strings.TrimRight(strings.TrimSpace(cfg.GetString(lineconfig.PublicURL)), "/"), client: link.Client(0),
		wait: cfg.GetDuration(lineconfig.SlowReply), pending: cfg.GetString(lineconfig.PendingText),
		label: cfg.GetString(lineconfig.ButtonLabel), delivered: cfg.GetString(lineconfig.DeliveredText),
		interrupted: cfg.GetString(lineconfig.InterruptedText), expired: cfg.GetString(lineconfig.ExpiredText),
		replies: map[string]reply{}, served: map[string]string{}, names: map[string]known{}, slow: map[string]*slow{},
		waiting: map[string]string{}}
	var info struct {
		ID   string `json:"userId"`
		Name string `json:"displayName"`
	}
	if err := a.call(ctx, http.MethodGet, "/v2/bot/info", nil, &info); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && failed.Status == http.StatusUnauthorized {
			return nil, errors.New("LINE rejected the channel access token. Issue a new token and update Access token in /settings line.")
		}
		return nil, fmt.Errorf("Unable to reach LINE: %w. Check your internet connection.", err)
	}
	a.id, a.name = info.ID, info.Name
	// Clear temporary served files left by an earlier run.
	os.RemoveAll(a.keeping())
	path := cfg.GetString(lineconfig.WebhookPath)
	mux := http.NewServeMux()
	mux.HandleFunc(path, a.posted)
	// Health endpoint for reverse proxies and tunnels.
	mux.HandleFunc("GET "+strings.TrimRight(path, "/")+"/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","platform":"line"}`)
	})
	mux.HandleFunc(mediaPath, a.serve)
	// Without a listener of its own, or when another profile already holds its address, the webhook and reply media are served on the
	// shared webhook listener under /p/<profile>/, where each request is still checked with this channel's own secret.
	var err error
	switch a.address, err = link.Serve(cfg.GetString(lineconfig.WebhookListen), link.Written(lineconfig.WebhookListen), mux); {
	case err != nil:
		if a.shared = link.Publish(mux); a.shared == "" {
			return nil, err
		}
		link.Tell(fmt.Sprintf("%v. LINE webhooks are served on the shared webhook listener instead. Enter the address /platforms shows "+
			"as Webhook URL in the LINE Developers console.", strings.TrimRight(err.Error(), ".")))
	case a.address == "":
		if a.shared = link.Publish(mux); a.shared != "" {
			link.Log().Info().
				Msg("LINE webhooks are served on the shared webhook listener; enter the address /platforms shows as Webhook URL in the LINE " +
					"Developers console")
		}
	}
	// The console takes the Public address when one is set, since it is where LINE reaches icebath.
	switch {
	case a.public != "":
		link.Served(a.public + path)
	case a.shared != "":
		link.Served(a.shared + path)
	default:
		link.ServedOwn(a.address, path)
	}
	return a, nil
}

// mediaBase returns the public HTTPS address LINE downloads reply attachments from: Public address when set, otherwise the shared
// webhook listener's when it is served there over HTTPS, since LINE fetches media only over HTTPS. It is empty when neither is.
func (a *account) mediaBase() string {
	if a.public != "" {
		return a.public
	}
	if strings.HasPrefix(a.shared, "https://") {
		return a.shared
	}
	return ""
}

func (a *account) Identity() gateway.Person {
	return gateway.Person{ID: a.id, Name: a.name, Bot: true}
}

// Close removes temporary served reply files.
func (a *account) Close() error {
	os.RemoveAll(a.keeping())
	return nil
}

// call sends an authenticated JSON request to the LINE Messaging API.
func (a *account) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return wire.JSON(ctx, a.client, method, a.base+path, http.Header{"Authorization": {"Bearer " + a.token}}, body, out)
}

// Incoming LINE webhook event payload.
type event struct {
	Type       string `json:"type"`
	ReplyToken string `json:"replyToken"`
	Timestamp  int64  `json:"timestamp"`
	Source     struct {
		Type  string `json:"type"`
		User  string `json:"userId"`
		Group string `json:"groupId"`
		Room  string `json:"roomId"`
	} `json:"source"`
	Message *struct {
		ID       string   `json:"id"`
		Type     string   `json:"type"`
		Text     string   `json:"text"`
		FileName string   `json:"fileName"`
		FileSize int64    `json:"fileSize"`
		Duration float64  `json:"duration"`
		Quoted   string   `json:"quotedMessageId"`
		Title    string   `json:"title"`
		Address  string   `json:"address"`
		Keywords []string `json:"keywords"`
		Mention  *struct {
			Mentionees []struct {
				Index  int    `json:"index"`
				Length int    `json:"length"`
				Self   bool   `json:"isSelf"`
				UserID string `json:"userId"`
			} `json:"mentionees"`
		} `json:"mention"`
	} `json:"message"`
	Postback *struct {
		Data string `json:"data"`
	} `json:"postback"`
	// Unsent (withdrawn) message reference.
	Unsend *struct {
		ID string `json:"messageId"`
	} `json:"unsend"`
}

// Posted dispatches mounted HTTP API requests between media downloads and webhook events.
func (a *account) Posted(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, mediaPath) {
		a.serve(w, r)
		return
	}
	a.posted(w, r)
}

// posted verifies the X-Line-Signature HMAC and dispatches webhook events.
func (a *account) posted(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil || r.Method != http.MethodPost {
		http.Error(w, "Method not allowed; send a POST request.", http.StatusBadRequest)
		return
	}
	mac := hmac.New(sha256.New, []byte(a.secret))
	mac.Write(body)
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Line-Signature")), []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))) != 1 {
		http.Error(w, "Invalid LINE webhook signature.", http.StatusForbidden)
		return
	}
	var post struct {
		Events []event `json:"events"`
	}
	if json.Unmarshal(body, &post) != nil {
		http.Error(w, "Invalid LINE webhook payload.", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	for _, e := range post.Events {
		a.arrived(e)
	}
}

// arrived handles one LINE event: message, postback, unsend, or membership notification.
func (a *account) arrived(e event) {
	place := gateway.Chat{ID: e.Source.User, Kind: gateway.Direct}
	if group := strs.Filled(e.Source.Group, e.Source.Room); group != "" {
		place = gateway.Chat{ID: group, Kind: gateway.Group}
	}
	switch e.Type {
	case "unsend":
		if e.Unsend != nil && e.Unsend.ID != "" && place.ID != "" {
			a.link.Receive(gateway.Message{ID: e.Unsend.ID, Chat: place, Withdrawn: true})
		}
		return
	case "follow", "unfollow", "join", "leave":
		a.link.Log().Info().Str("event", e.Type).Str("chat", a.link.Hashed(place.ID)).Msg("LINE membership event received")
		return
	case "message", "postback":
	default:
		return
	}
	if e.Source.User == "" || a.id != "" && e.Source.User == a.id {
		return
	}
	if e.Postback != nil {
		if id, ok := fetching(e.Postback.Data); ok {
			go a.fetched(place.ID, id, e.ReplyToken)
			return
		}
	}
	if e.ReplyToken != "" {
		a.mu.Lock()
		a.replies[place.ID] = reply{e.ReplyToken, time.Now(), time.Now().Add(replyFor)}
		a.mu.Unlock()
	}
	from := gateway.Person{ID: e.Source.User, Name: a.called(e.Source.User, e.Source.Group)}
	if e.Postback != nil {
		a.link.Receive(gateway.Message{ID: e.ReplyToken, Chat: place, From: from, Press: &gateway.Press{Data: e.Postback.Data}})
		return
	}
	m := e.Message
	if m == nil {
		return
	}
	out := gateway.Message{ID: m.ID, Chat: place, From: from, Time: time.UnixMilli(e.Timestamp), Mentioned: place.Kind == gateway.Direct}
	if m.Quoted != "" {
		out.Reply = &gateway.Quote{ID: m.Quoted}
	}
	switch m.Type {
	case "text":
		text := m.Text
		// Strip self-mentions from back to front so earlier rune indices remain valid.
		if m.Mention != nil {
			units := []rune(text)
			for i := len(m.Mention.Mentionees) - 1; i >= 0; i-- {
				named := m.Mention.Mentionees[i]
				if named.Self && named.Index >= 0 && named.Index+named.Length <= len(units) {
					out.Mentioned = true
					units = append(units[:named.Index], units[named.Index+named.Length:]...)
				}
			}
			text = string(units)
		}
		out.Text = strings.TrimSpace(text)
	case "image":
		out.Files = []gateway.File{{Kind: gateway.Image, ID: m.ID, Name: "image.jpg", MIME: "image/jpeg"}}
	case "audio":
		out.Files = []gateway.File{{Kind: gateway.Voice, ID: m.ID, Name: "audio.m4a", MIME: "audio/mp4", Seconds: m.Duration / 1000}}
	case "video":
		out.Files = []gateway.File{{Kind: gateway.Video, ID: m.ID, Name: "video.mp4", MIME: "video/mp4", Seconds: m.Duration / 1000}}
	case "file":
		out.Files = []gateway.File{{Kind: gateway.KindOf(m.FileName), ID: m.ID, Name: m.FileName, Size: m.FileSize}}
	case "location":
		out.Text = strings.TrimSpace(fmt.Sprintf("[The user shared a location: %s %s]", m.Title, m.Address))
	case "sticker":
		out.Text = "[The user sent a sticker]"
		if len(m.Keywords) > 0 {
			out.Text = "[The user sent a sticker: " + strings.Join(m.Keywords, ", ") + "]"
		}
	default:
		out.Text = "[The user sent an unsupported LINE " + m.Type + " message]"
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	a.link.Receive(out)
}

// called fetches and caches a user's display name (returns "" if unavailable).
func (a *account) called(user, group string) string {
	a.mu.Lock()
	found, ok := a.names[user]
	a.mu.Unlock()
	if ok && time.Since(found.at) < knownFor {
		return found.name
	}
	path := "/v2/bot/profile/" + url.PathEscape(user)
	if group != "" {
		path = "/v2/bot/group/" + url.PathEscape(group) + "/member/" + url.PathEscape(user)
	}
	var profile struct {
		Name string `json:"displayName"`
	}
	a.call(a.link.Context(), http.MethodGet, path, nil, &profile)
	a.mu.Lock()
	a.names[user] = known{profile.Name, time.Now()}
	a.mu.Unlock()
	return profile.Name
}

// Describe fetches metadata for a LINE group, room, or user chat.
func (a *account) Describe(ctx context.Context, id string) (gateway.Chat, error) {
	switch {
	case strings.HasPrefix(id, "C"):
		var summary struct {
			Name string `json:"groupName"`
		}
		if err := a.call(ctx, http.MethodGet, "/v2/bot/group/"+url.PathEscape(id)+"/summary", nil, &summary); err != nil {
			return gateway.Chat{}, err
		}
		return gateway.Chat{ID: id, Kind: gateway.Group, Title: summary.Name}, nil
	case strings.HasPrefix(id, "R"):
		return gateway.Chat{ID: id, Kind: gateway.Group}, nil
	}
	return gateway.Chat{ID: id, Kind: gateway.Direct, Title: a.called(id, "")}, nil
}

// Fetch downloads an incoming attachment from LINE's data API.
func (a *account) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, a.data+"/v2/bot/message/"+url.PathEscape(file.ID)+"/content", nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+a.token)
	response, err := a.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, fmt.Errorf("LINE returned %s while downloading the file.", response.Status)
	}
	return response.Body, nil
}

// serve delivers temporary reply media files by token.
func (a *account) serve(w http.ResponseWriter, r *http.Request) {
	// Extract the token immediately following mediaPath, even when mounted under an API prefix.
	_, named, _ := strings.Cut(r.URL.Path, mediaPath)
	word, _, _ := strings.Cut(named, "/")
	a.mu.Lock()
	path := a.served[word]
	a.mu.Unlock()
	if path == "" {
		http.NotFound(w, r)
		return
	}
	http.ServeFile(w, r, path)
}

// reachable returns a public URL for file, staging local files under the public address LINE downloads media from (mediaBase).
func (a *account) reachable(file gateway.File) string {
	if file.URL != "" && file.Path == "" {
		return file.URL
	}
	base := a.mediaBase()
	if base == "" || file.Path == "" {
		return ""
	}
	word := strs.Token(24)
	// Stage a link or copy because LINE fetches media asynchronously after the source file may be cleaned up.
	path, own := a.keep(word, file.Path)
	a.mu.Lock()
	a.served[word] = path
	a.mu.Unlock()
	time.AfterFunc(servedFor, func() {
		a.mu.Lock()
		delete(a.served, word)
		a.mu.Unlock()
		if own {
			os.Remove(path)
		}
	})
	return base + mediaPath + word + "/" + url.PathEscape(strs.Filled(file.Name, filepath.Base(file.Path)))
}

// keeping returns the directory used to stage temporary reply media files.
func (a *account) keeping() string {
	return filepath.Join(a.link.Folder(), "served")
}

// keep hard-links or copies from into the temporary served directory, returning the path and whether it is owned by this account.
func (a *account) keep(word, from string) (string, bool) {
	dir := a.keeping()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return from, false
	}
	path := filepath.Join(dir, word+filepath.Ext(from))
	if os.Link(from, path) == nil {
		return path, true
	}
	source, err := os.Open(from)
	if err != nil {
		return from, false
	}
	defer source.Close()
	kept, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return from, false
	}
	_, err = io.Copy(kept, source)
	if closing := kept.Close(); err != nil || closing != nil {
		os.Remove(path)
		return from, false
	}
	return path, true
}

// cover returns the public URL for the 1x1 video preview thumbnail.
func (a *account) cover() string {
	path := filepath.Join(a.link.Folder(), "preview.png")
	if !fsx.IsFile(path) && fsx.Write(path, preview, 0o600) != nil {
		return ""
	}
	return a.reachable(gateway.File{Path: path, Name: "preview.png"})
}

// size returns the byte size of file from disk or its metadata.
func size(file gateway.File) int64 {
	if file.Path == "" {
		return file.Size
	}
	if info, err := os.Stat(file.Path); err == nil {
		return info.Size()
	}
	return 0
}

// messages converts an outgoing reply into LINE Messaging API message objects.
func (a *account) messages(out gateway.Outgoing) []map[string]any {
	var messages []map[string]any
	var notes []string
	for _, file := range out.Files {
		name := strs.Filled(file.Name, filepath.Base(file.Path), "the file")
		lower := strings.ToLower(name)
		played := file.Kind == gateway.Video || file.Kind == gateway.Animation ||
			(file.Kind == gateway.Audio || file.Kind == gateway.Voice) && (strings.HasSuffix(lower, ".m4a") || strings.HasSuffix(lower, ".mp3"))
		pictured := file.Kind == gateway.Image || file.Kind == gateway.Sticker
		switch bytes := size(file); {
		case pictured && bytes > pictureLimit:
			notes = append(notes, name+" was not sent: LINE images are limited to 10 MB.")
			continue
		case played && bytes > playedLimit:
			notes = append(notes, name+" was not sent: LINE audio and video files are limited to 200 MB.")
			continue
		}
		address := a.reachable(file)
		switch {
		case address == "":
			notes = append(notes, name+" could not be sent: LINE requires a configured Public address to fetch files.")
		case pictured:
			messages = append(messages, map[string]any{"type": "image", "originalContentUrl": address, "previewImageUrl": address})
		case played && (file.Kind == gateway.Video || file.Kind == gateway.Animation):
			cover := strs.Filled(a.cover(), address)
			messages = append(messages, map[string]any{"type": "video", "originalContentUrl": address, "previewImageUrl": cover})
		case played:
			messages = append(messages, map[string]any{"type": "audio", "originalContentUrl": address, "duration": max(int(file.Seconds*1000), 1000)})
		default:
			notes = append(notes, name+": "+address)
		}
	}
	// File link notes can push text over LINE's limit, so split first and attach quick replies to the final text message.
	text := strings.TrimSpace(strings.Join(append([]string{out.Text}, notes...), "\n"))
	var texts []map[string]any
	for _, part := range gateway.Split(text, messageLimit, func(part string) string { return part }, markup.UTF16) {
		texts = append(texts, map[string]any{"type": "text", "text": part})
	}
	if len(texts) > 0 {
		var items []map[string]any
		for _, row := range out.Buttons {
			for _, button := range row {
				label := strs.Fit(button.Label, labelLimit, "...")
				action := map[string]any{"type": "postback", "label": label, "data": button.Data,
					"displayText": strs.Fit(button.Label, displayLimit, "...")}
				if button.URL != "" {
					action = map[string]any{"type": "uri", "label": label, "uri": button.URL}
				}
				if len(items) < mostChoices {
					items = append(items, map[string]any{"type": "action", "action": action})
				}
			}
		}
		if len(items) > 0 {
			texts[len(texts)-1]["quickReply"] = map[string]any{"items": items}
		}
	}
	return append(texts, messages...)
}

// Send delivers a reply using an active free reply token when valid, falling back to paid push messages or a pending slow-reply buffer.
func (a *account) Send(ctx context.Context, place gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	messages := a.messages(out)
	if out.Role == gateway.Answer && a.hold(place.ID, messages) {
		return gateway.Sent{}, nil
	}
	a.mu.Lock()
	free := a.replies[place.ID]
	delete(a.replies, place.ID)
	a.mu.Unlock()
	return a.post(ctx, place.ID, free, messages)
}

// post sends messages in batches of 5, using replyToken for the first batch if still valid and push for any remainder.
func (a *account) post(ctx context.Context, chat string, free reply, messages []map[string]any) (gateway.Sent, error) {
	var sent gateway.Sent
	for len(messages) > 0 {
		batch := messages[:min(len(messages), mostMessages)]
		messages = messages[len(batch):]
		var posted struct {
			Sent []struct {
				ID string `json:"id"`
			} `json:"sentMessages"`
		}
		err := errors.New("no free answer")
		if free.token != "" && time.Now().Before(free.until) {
			err = a.call(ctx, http.MethodPost, "/v2/bot/message/reply", map[string]any{"replyToken": free.token, "messages": batch}, &posted)
			free = reply{}
		}
		// Fall back to push if the reply token was already spent or expired.
		if err != nil {
			err = a.call(ctx, http.MethodPost, "/v2/bot/message/push", map[string]any{"to": chat, "messages": batch}, &posted)
		}
		if err != nil {
			failed, ok := errors.AsType[*wire.Error](err)
			switch {
			case ok && (failed.Status == http.StatusForbidden || failed.Status == http.StatusNotFound):
				// LINE refusing a push to the chat or not knowing it means the chat is lost for good, so scheduled deliveries stop
				// trying it until it is reached again.
				return sent, gateway.RefuseGone(fmt.Errorf("LINE rejected the request: %s", strs.Line(failed.Body)))
			case ok && failed.Status == http.StatusBadRequest:
				return sent, gateway.Refuse(fmt.Errorf("LINE rejected the request: %s", strs.Line(failed.Body)))
			}
			return sent, err
		}
		for _, message := range posted.Sent {
			sent.IDs = append(sent.IDs, message.ID)
		}
	}
	return sent, nil
}

// hold buffers answer messages for a slow-reply retrieval button if the chat is waiting on one.
func (a *account) hold(chat string, messages []map[string]any) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	waited := a.slow[a.waiting[chat]]
	if waited == nil || waited.stopped || waited.given {
		return false
	}
	waited.messages = append(waited.messages, messages...)
	return true
}

// Typing shows the LINE loading indicator in 1-to-1 chats and triggers the slow-reply button if the reply token nears expiry.
func (a *account) Typing(ctx context.Context, place gateway.Chat) error {
	a.button(ctx, place.ID)
	if place.Kind != gateway.Direct && !strings.HasPrefix(place.ID, "U") {
		return nil
	}
	return a.call(ctx, http.MethodPost, "/v2/bot/chat/loading/start", map[string]any{"chatId": place.ID, "loadingSeconds": 10}, nil)
}

// carried encodes the postback payload for a slow-reply retrieval button.
func carried(id string) string {
	encoded, _ := json.Marshal(map[string]string{"action": fetchAction, "request_id": id})
	return string(encoded)
}

// fetching extracts the slow-reply request ID from a retrieval button postback payload.
func fetching(pressed string) (string, bool) {
	var named struct {
		Action string `json:"action"`
		ID     string `json:"request_id"`
	}
	if json.Unmarshal([]byte(pressed), &named) != nil || named.Action != fetchAction || named.ID == "" {
		return "", false
	}
	return named.ID, true
}

// button spends the free reply token on a retrieval button when a reply exceeds SlowReply before completion.
func (a *account) button(ctx context.Context, chat string) {
	if a.wait <= 0 {
		return
	}
	a.mu.Lock()
	free, ok := a.replies[chat]
	_, waiting := a.waiting[chat]
	if !ok || waiting || time.Since(free.at) < a.wait || !time.Now().Before(free.until) {
		a.mu.Unlock()
		return
	}
	delete(a.replies, chat)
	for id, old := range a.slow {
		if time.Since(old.at) > slowKept {
			delete(a.slow, id)
		}
	}
	id := strs.Token(16)
	a.slow[id] = &slow{at: time.Now()}
	a.waiting[chat] = id
	a.mu.Unlock()
	label := a.label
	message := map[string]any{"type": "template", "altText": strs.Fit(a.pending, altLimit, "..."), "template": map[string]any{"type": "buttons",
		"text": strs.Fit(a.pending, templateText, "..."), "actions": []map[string]any{{"type": "postback", "label": strs.Fit(label, labelLimit, "..."),
			"data": carried(id), "displayText": strs.Fit(label, displayLimit, "...")}}}}
	if err := a.call(ctx, http.MethodPost, "/v2/bot/message/reply", map[string]any{"replyToken": free.token,
		"messages": []map[string]any{message}}, nil); err != nil {
		a.link.Log().Warn().Str("chat", chat).Err(err).Msg("Failed to send slow-reply retrieval button")
		a.mu.Lock()
		delete(a.slow, id)
		delete(a.waiting, chat)
		a.mu.Unlock()
	}
}

// fetched responds to a slow-reply retrieval button tap using the postback's free reply token.
func (a *account) fetched(chat, id, token string) {
	ctx, cancel := context.WithTimeout(a.link.Context(), callLimit)
	defer cancel()
	said := func(text string) []map[string]any { return []map[string]any{{"type": "text", "text": text}} }
	a.mu.Lock()
	waited := a.slow[id]
	var messages []map[string]any
	settles := false
	switch {
	case waited == nil:
		messages = said(a.expired)
	case waited.given:
		messages = said(a.delivered)
	case waited.messages != nil:
		messages, settles = waited.messages, true
	case waited.stopped:
		messages, settles = said(a.interrupted), true
	default:
		messages = said(a.pending)
	}
	a.mu.Unlock()
	if _, err := a.post(ctx, chat, reply{token: token, until: time.Now().Add(replyFor)}, messages); err != nil {
		a.link.Log().Warn().Str("chat", chat).Err(err).Msg("Failed to deliver delayed reply")
		return
	}
	if settles {
		a.mu.Lock()
		waited.given = true
		a.mu.Unlock()
	}
}

// Finished marks any pending slow reply as stopped if no answer was produced before the run ended.
func (a *account) Finished(_ context.Context, chat gateway.Chat) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.waiting[chat.ID]
	if !ok {
		return
	}
	delete(a.waiting, chat.ID)
	if waited := a.slow[id]; waited != nil && waited.messages == nil {
		waited.stopped = true
	}
}

// Confidential reports that a direct chat here reaches only the person in it (a user chat; groups and rooms arrive as group chats), so /login may post a sign-in link and code
// there.
func (a *account) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
