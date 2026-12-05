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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	lineconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/line/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// LINE's documented Messaging API limits: 5,000 characters in a text message, 5 messages in one call, and 13 quick reply buttons under a
// message. The host splits a longer reply into several messages, and text the account adds to a reply is split the same way.
const (
	messageLimit = 5000
	mostMessages = 5
	mostChoices  = 13
)

// LINE's documented limits for fields that can't be split, each cut at its limit with "...": 20 characters in an action label, 300 in a
// postback's display text, 400 in a template message's alternative text, and 160 in a buttons template's text.
const (
	labelLimit   = 20
	displayLimit = 300
	altLimit     = 400
	templateText = 160
)

// Largest picture LINE shows, and largest recording or video
const (
	pictureLimit = 10 << 20
	playedLimit  = 200 << 20
)

// Longest a call of LINE's API may take
const callLimit = 30 * time.Second

// Largest post of LINE's that is read
const maxPost = 4 << 20

// How long the token of a message stays good for answering it free of charge, a little under the minute LINE gives
const replyFor = 50 * time.Second

// How long a file of a reply is served for LINE and the people's phones to fetch, and what what people call names knows them for
const (
	servedFor = 30 * time.Minute
	knownFor  = time.Hour
)

// How long a slow reply waits for a press of its button
const slowKept = 24 * time.Hour

// Path the files of replies are served under
const mediaPath = "/line/media/"

// What the button of a slow reply carries, which a press of it hands back
const fetchAction = "show_response"

// The picture a video shows before it plays, which LINE asks for: one pixel that shows nothing
var preview = []byte{
	0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
	0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x08, 0x06, 0x00, 0x00, 0x00, 0x1f, 0x15, 0xc4,
	0x89, 0x00, 0x00, 0x00, 0x0d, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9c, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x00, 0x05, 0x00, 0x01, 0x00, 0x37, 0x7a, 0x7f, 0xf2, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
	0x44, 0xae, 0x42, 0x60, 0x82,
}

const hint = "You are on LINE, in plain text: no Markdown, because its markup would show literally. Keep replies short and " +
	"conversational. To send a file, put MEDIA:/absolute/path on its own line: images, audio and video show in the chat when the " +
	"account has a public address, and other files are sent as a link."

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

// A profile's official account on LINE
type account struct {
	link                              *gateway.Link
	base, data, token, secret, public string
	client                            *http.Client
	// Who the account is, and the address of this computer LINE's posts are taken on
	id, name, address string
	// How long a reply may take before the button that fetches it is sent, never when zero, and the texts of that button
	wait                                            time.Duration
	pending, label, delivered, interrupted, expired string

	mu sync.Mutex
	// Token of the last message of each chat, good for one free answer until its time is up
	replies map[string]reply
	// Files of replies served for LINE to fetch, by the word their address carries
	served map[string]string
	names  map[string]known
	// Slow replies by the id their button carries, and the one each chat waits on
	slow    map[string]*slow
	waiting map[string]string
}

type reply struct {
	token string
	// When the message arrived, and until when its token is good
	at, until time.Time
}

type known struct {
	name string
	at   time.Time
}

// A reply that took longer than the profile waits: the free answer to its message went to a button that fetches it, and what it comes
// to waits for a press of the button, which LINE answers for free again
type slow struct {
	// The reply as the messages LINE takes, nil while it is written
	messages []map[string]any
	// It ended with no answer, and its answer was given to a press of the button
	stopped, given bool
	at             time.Time
}

// Checks the token and takes LINE's posts on the address the settings name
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
			return nil, errors.New("LINE does not take the channel access token. Issue a new one and put it into Access token in /settings line.")
		}
		return nil, fmt.Errorf("LINE can't be reached: %w. Check that this computer reaches the internet.", err)
	}
	a.id, a.name = info.ID, info.Name
	// What an earlier connection kept to serve is served by nobody now
	os.RemoveAll(a.keeping())
	path := cfg.GetString(lineconfig.WebhookPath)
	mux := http.NewServeMux()
	mux.HandleFunc(path, a.posted)
	// What watches the tunnel or the proxy in front of the address asks here whether LINE's posts are taken
	mux.HandleFunc("GET "+strings.TrimRight(path, "/")+"/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","platform":"line"}`)
	})
	mux.HandleFunc(mediaPath, a.serve)
	var err error
	if a.address, err = link.Serve(cfg.GetString(lineconfig.WebhookListen), link.Written(lineconfig.WebhookListen), mux); err != nil {
		return nil, err
	}
	return a, nil
}

func (a *account) Identity() gateway.Person {
	return gateway.Person{ID: a.id, Name: a.name, Bot: true}
}

// The files kept to be served go with the connection that served them
func (a *account) Close() error {
	os.RemoveAll(a.keeping())
	return nil
}

// Calls LINE's API with a JSON body, none for nil, the answer read into out
func (a *account) call(ctx context.Context, method, path string, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	return wire.JSON(ctx, a.client, method, a.base+path, http.Header{"Authorization": {"Bearer " + a.token}}, body, out)
}

// One thing LINE tells the account of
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
	// The message its writer took back
	Unsend *struct {
		ID string `json:"messageId"`
	} `json:"unsend"`
}

// Takes what arrives for the account at an address other than its own, such as that of the HTTP API: a post of LINE's, or the fetch
// of a file of a reply, which the path tells apart
func (a *account) Posted(w http.ResponseWriter, r *http.Request) {
	if strings.Contains(r.URL.Path, mediaPath) {
		a.serve(w, r)
		return
	}
	a.posted(w, r)
}

// Takes one post of LINE's, which must carry the signature of the channel's secret
func (a *account) posted(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	if err != nil || r.Method != http.MethodPost {
		http.Error(w, "LINE posts here.", http.StatusBadRequest)
		return
	}
	mac := hmac.New(sha256.New, []byte(a.secret))
	mac.Write(body)
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Line-Signature")), []byte(base64.StdEncoding.EncodeToString(mac.Sum(nil)))) != 1 {
		http.Error(w, "The signature is wrong.", http.StatusForbidden)
		return
	}
	var post struct {
		Events []event `json:"events"`
	}
	if json.Unmarshal(body, &post) != nil {
		http.Error(w, "That is not a LINE post.", http.StatusBadRequest)
		return
	}
	w.WriteHeader(http.StatusOK)
	for _, e := range post.Events {
		a.arrived(e)
	}
}

// Hands one event to the host: a message as what the user wrote and sent, a picked choice as a press, and a message its writer
// took back as one that is gone. A press of the button of a slow reply is answered here, and what the account wrote itself is left out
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
		a.link.Log().Info().Str("event", e.Type).Str("chat", place.ID).Msg("LINE reported that the account joined or left a chat")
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
		// The name that calls the account is no part of what the user asks. It is cut out last name first so the places of the others hold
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
		out.Text = strings.TrimSpace(fmt.Sprintf("[The user shared a place: %s %s]", m.Title, m.Address))
	case "sticker":
		out.Text = "[The user sent a sticker]"
		if len(m.Keywords) > 0 {
			out.Text = "[The user sent a sticker: " + strings.Join(m.Keywords, ", ") + "]"
		}
	default:
		out.Text = "[The user sent a LINE " + m.Type + " message, which can't be read here]"
	}
	if out.Text == "" && len(out.Files) == 0 {
		return
	}
	a.link.Receive(out)
}

// What a user is called on LINE, asked of LINE once in a while. Empty when LINE does not tell, as for someone who is no friend of
// the account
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

// What LINE tells of a chat: a group by the name LINE gives it, a room of several people, or the user of a chat with one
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

// Reads the bytes of a file a user sent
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
		return nil, fmt.Errorf("LINE answered %s for the file.", response.Status)
	}
	return response.Body, nil
}

// Serves a file of a reply to whoever knows the word its address carries, which LINE and the people's phones fetch it by
func (a *account) serve(w http.ResponseWriter, r *http.Request) {
	// The word follows the path of the files wherever that path starts, as it starts later at the address of the HTTP API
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

// reachable returns a reply file's public address: the file's own URL when it has a URL, otherwise a temporary address under the
// account's public address. It is empty when the account has no public address
func (a *account) reachable(file gateway.File) string {
	if file.URL != "" && file.Path == "" {
		return file.URL
	}
	if a.public == "" || file.Path == "" {
		return ""
	}
	word := strs.Token(24)
	// LINE and the phones fetch the file after the reply was sent, when what the reply named may be gone, as what a reply was read
	// aloud into is, so what is served is a file the account keeps for as long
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
	return a.public + mediaPath + word + "/" + url.PathEscape(strs.Filled(file.Name, filepath.Base(file.Path)))
}

// Folder of the account the files of replies are kept in while they are served
func (a *account) keeping() string {
	return filepath.Join(a.link.Folder(), "served")
}

// Keeps the bytes of a file under the word in the account's own folder, as another name of the same file where the disk lets one be
// given and a copy where it does not. Gives the path kept and that it is the account's own, the file itself where neither could be made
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

// Public address of the picture a video shows before it plays, served for as long as the video
func (a *account) cover() string {
	path := filepath.Join(a.link.Folder(), "preview.png")
	if !fsx.IsFile(path) && fsx.Write(path, preview, 0o600) != nil {
		return ""
	}
	return a.reachable(gateway.File{Path: path, Name: "preview.png"})
}

// Bytes of a file of this computer, zero for one at an address or one that can't be read
func size(file gateway.File) int64 {
	if file.Path == "" {
		return file.Size
	}
	if info, err := os.Stat(file.Path); err == nil {
		return info.Size()
	}
	return 0
}

// The message as the messages LINE takes: its text with the choices under it, then each file by its kind where LINE can fetch it, a
// link to it where LINE shows no such kind, and a line saying so for one LINE can't reach at all or that is larger than LINE shows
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
			notes = append(notes, name+" was not sent: LINE shows pictures of up to 10 MB.")
			continue
		case played && bytes > playedLimit:
			notes = append(notes, name+" was not sent: LINE plays recordings and videos of up to 200 MB.")
			continue
		}
		address := a.reachable(file)
		switch {
		case address == "":
			notes = append(notes, name+" could not be sent: LINE fetches files from a public address, and the account has no public address.")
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
	// The notes about files can push the text past LINE's limit, so it is split into several text messages, and the quick replies go
	// under the last one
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

// Sends the message into the chat: as the free answer to the chat's last message while its token is good, otherwise pushed, which LINE
// counts against the account's monthly allowance. The answer of a reply whose button was sent for being slow waits for a press of it
// instead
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

// Sends messages into the chat five to a call: the first five as the free answer of the token while it is good, the rest pushed, as
// are those LINE no longer takes the token for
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
		// A token LINE no longer takes is no reason to lose the answer
		if err != nil {
			err = a.call(ctx, http.MethodPost, "/v2/bot/message/push", map[string]any{"to": chat, "messages": batch}, &posted)
		}
		if err != nil {
			if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusBadRequest || failed.Status == http.StatusForbidden) {
				return sent, gateway.Refuse(fmt.Errorf("LINE refused it: %s", strs.Line(failed.Body)))
			}
			return sent, err
		}
		for _, message := range posted.Sent {
			sent.IDs = append(sent.IDs, message.ID)
		}
	}
	return sent, nil
}

// Keeps the answer of the chat's slow reply for a press of its button, false where the chat waits on no slow reply that still takes one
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

// Shows that an answer is being written, which LINE shows in a chat with one person alone. A reply that has taken longer than the
// profile waits first has the button that fetches it sent
func (a *account) Typing(ctx context.Context, place gateway.Chat) error {
	a.button(ctx, place.ID)
	if place.Kind != gateway.Direct && !strings.HasPrefix(place.ID, "U") {
		return nil
	}
	return a.call(ctx, http.MethodPost, "/v2/bot/chat/loading/start", map[string]any{"chatId": place.ID, "loadingSeconds": 10}, nil)
}

// What the button of a slow reply carries, which names the reply
func carried(id string) string {
	encoded, _ := json.Marshal(map[string]string{"action": fetchAction, "request_id": id})
	return string(encoded)
}

// The slow reply a press names, false for the press of any other button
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

// Spends the free answer to the chat's last message on the button that fetches the reply, once the reply has taken longer than the
// profile waits and while the token of the message is still good. A chat already waiting on a slow reply gets no second button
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
		a.link.Log().Warn().Str("chat", chat).Err(err).Msg("The button that fetches a slow reply could not be sent")
		a.mu.Lock()
		delete(a.slow, id)
		delete(a.waiting, chat)
		a.mu.Unlock()
	}
}

// Answers a press of the button of a slow reply for free, with the token of the press: with the reply where it came, otherwise with what
// became of it, that it was given already, stopped with no answer, is still being written, or is no longer kept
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
		a.link.Log().Warn().Str("chat", chat).Err(err).Msg("A slow reply could not be given")
		return
	}
	if settles {
		a.mu.Lock()
		waited.given = true
		a.mu.Unlock()
	}
}

// Settles the slow reply of the chat once the agent has nothing more to write there: one that came to no answer says so to a press of
// its button, and the chat waits on it no longer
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
