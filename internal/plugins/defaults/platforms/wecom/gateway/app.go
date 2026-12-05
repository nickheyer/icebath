package gateway

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	wecomconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/wecom/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Largest post of WeCom's that is read
const maxPost = 1 << 20

// Longest one call of WeCom's API may take
const callLimit = 60 * time.Second

// Codes WeCom answers with for a token it no longer takes
var staleToken = map[int]bool{40001: true, 40014: true, 42001: true}

// mostChoices is WeCom's documented limit of 6 buttons on a button card. labelLimit is the longest press answer shown on the pressed
// button, and the longest label the host puts on a button. WeCom does not document a hard limit for a button's text.
const (
	mostChoices = 6
	labelLimit  = 30
)

// card is a card of choices the app posted: the app it went out through, the chat it went to, and each button's label by its key.
type card struct {
	one    *account
	chat   gateway.Chat
	labels map[string]string
}

// What one app is set up with, as the settings hold it: the name it has among the others, none for the one of the section's own
// settings, its organisation, its secret, its number, and what its posts are signed and encrypted with
type setup struct {
	name, corp, secret, agent, token, key string
}

// The apps the settings set up whole: the one of the section's own settings first, then the others by their names
func declared(cfg *config.Config) []setup {
	all := []setup{{corp: cfg.GetString(wecomconfig.CorpID), secret: cfg.GetString(wecomconfig.CorpSecret),
		agent: cfg.GetString(wecomconfig.AgentID), token: cfg.GetString(wecomconfig.Token), key: cfg.GetString(wecomconfig.AESKey)}}
	more := cast.ToStringMap(cfg.Get(wecomconfig.Apps))
	for _, name := range slices.Sorted(maps.Keys(more)) {
		entry := cast.ToStringMap(more[name])
		all = append(all, setup{name: name, corp: cast.ToString(entry[wecomconfig.AppCorpID]), secret: cast.ToString(entry[wecomconfig.AppCorpSecret]),
			agent: cast.ToString(entry[wecomconfig.AppAgentID]), token: cast.ToString(entry[wecomconfig.AppToken]),
			key: cast.ToString(entry[wecomconfig.AppAESKey])})
	}
	var out []setup
	for _, s := range all {
		s.corp, s.secret, s.agent = strings.TrimSpace(s.corp), strings.TrimSpace(s.secret), strings.TrimSpace(s.agent)
		s.token, s.key = strings.TrimSpace(s.token), strings.TrimSpace(s.key)
		if s.corp != "" && s.secret != "" && s.agent != "" && s.token != "" && s.key != "" {
			out = append(out, s)
		}
	}
	return out
}

// What a user calls the app, and where its settings are
func (s setup) called() (string, string) {
	if s.name == "" {
		return "the WeCom app", "/settings wecom app"
	}
	return "the WeCom app " + s.name, "More apps in /settings wecom app"
}

// One app of an organisation's in WeCom: the name it has among the others, its organisation and its number, what its posts are sealed
// with, and the token its calls carry
type account struct {
	name, corp string
	agent      int
	seal       *seal
	token      *wire.Token
}

// The apps of a profile's organisations in WeCom, whose posts arrive at one address
type app struct {
	link    *gateway.Link
	api     string
	client  *http.Client
	address string
	// The apps the posts are for, the one of the section's own settings first
	accounts []*account

	mu sync.Mutex
	// The app each person last wrote to, by the organisation and the user
	wrote map[string]*account
	// cards has each card of choices by its task, and the oldest is removed first
	cards map[string]*card
	tasks []string
}

// Signs every app in, which says whether WeCom takes their secrets, and takes WeCom's posts on the address the settings name
func connectApp(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	a := &app{link: link, api: strings.TrimRight(cfg.GetString(wecomconfig.APIURL), "/"),
		client: link.Client(0), wrote: map[string]*account{}, cards: map[string]*card{}}
	for _, s := range declared(cfg) {
		one, err := a.signed(ctx, s)
		if err != nil {
			return nil, err
		}
		a.accounts = append(a.accounts, one)
	}
	if len(a.accounts) == 0 {
		return nil, errors.New("No WeCom app is set up whole. Fill in the organisation id, the secret, the number, the token and the key in " +
			"/settings wecom app.")
	}
	path := cfg.GetString(wecomconfig.Path)
	mux := http.NewServeMux()
	mux.HandleFunc(path, a.Posted)
	// Whoever looks after the address can see that it answers
	if path != "/health" {
		mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"status":"ok","platform":"wecom_callback"}`)
		})
	}
	var err error
	if a.address, err = link.Serve(cfg.GetString(wecomconfig.Listen), link.Written(wecomconfig.Listen), mux); err != nil {
		return nil, err
	}
	return a, nil
}

// Signs one app in, which says whether WeCom takes its secret
func (a *app) signed(ctx context.Context, s setup) (*account, error) {
	called, where := s.called()
	one := &account{name: s.name, corp: s.corp}
	var err error
	if one.agent, err = strconv.Atoi(s.agent); err != nil {
		return nil, fmt.Errorf("The number of %s is not a number. Check it in %s.", called, where)
	}
	if one.seal, err = newSeal(s.token, s.key, s.corp); err != nil {
		return nil, fmt.Errorf("The encoding key for %s is not the 43 characters WeCom issues. Check it in %s.", called, where)
	}
	one.token = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) { return a.signIn(ctx, s.corp, s.secret) }}
	if _, err := one.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*refusal](err); ok {
			return nil, fmt.Errorf("WeCom does not accept the organisation id and secret for %s: %s. Check them in %s.", called, failed.message, where)
		}
		return nil, fmt.Errorf("WeCom could not be reached to sign %s in: %w", called, err)
	}
	return one, nil
}

// What every answer of WeCom's API says of how the call went
type status struct {
	Code    int    `json:"errcode"`
	Message string `json:"errmsg"`
}

// Asks WeCom for a token of an app
func (a *app) signIn(ctx context.Context, corp, secret string) (string, time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	var granted struct {
		status
		Token   string `json:"access_token"`
		Seconds int    `json:"expires_in"`
	}
	address := a.api + "/cgi-bin/gettoken?" + url.Values{"corpid": {corp}, "corpsecret": {secret}}.Encode()
	if err := wire.JSON(ctx, a.client, http.MethodGet, address, nil, nil, &granted); err != nil {
		return "", 0, err
	}
	if granted.Code != 0 {
		return "", 0, &refusal{code: granted.Code, message: granted.Message}
	}
	return granted.Token, time.Duration(granted.Seconds) * time.Second, nil
}

// Calls WeCom's API with the app's token and reads the answer into out, once more with a new token when WeCom no longer takes the one
// kept. An answer whose code is no success is a *refusal
func (a *app) call(ctx context.Context, one *account, path string, query url.Values, body, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	for try := 0; ; try++ {
		token, err := one.token.Get(ctx)
		if err != nil {
			return err
		}
		asked := url.Values{"access_token": {token}}
		for key, values := range query {
			asked[key] = values
		}
		var answer json.RawMessage
		if err := wire.JSON(ctx, a.client, http.MethodPost, a.api+path+"?"+asked.Encode(), nil, body, &answer); err != nil {
			return err
		}
		var said status
		json.Unmarshal(answer, &said)
		if staleToken[said.Code] && try == 0 {
			one.token.Drop()
			continue
		}
		if said.Code != 0 {
			return &refusal{code: said.Code, message: said.Message}
		}
		if out != nil {
			return json.Unmarshal(answer, out)
		}
		return nil
	}
}

// The app of the name, the first app for a name none has
func (a *app) named(name string) *account {
	for _, one := range a.accounts {
		if one.name == name {
			return one
		}
	}
	return a.accounts[0]
}

// The app a message to the chat goes out through: the one the user last wrote to in the chat's organisation, otherwise the first of that
// organisation. For a chat that names no organisation, the one the user last wrote to where that is one app alone. Otherwise the first app
func (a *app) through(chat gateway.Chat) *account {
	a.mu.Lock()
	defer a.mu.Unlock()
	if chat.Scope != "" {
		if one := a.wrote[chat.Scope+":"+chat.ID]; one != nil {
			return one
		}
		for _, one := range a.accounts {
			if one.corp == chat.Scope {
				return one
			}
		}
	}
	var found *account
	for key, one := range a.wrote {
		if strings.HasSuffix(key, ":"+chat.ID) {
			if found != nil && found != one {
				return a.accounts[0]
			}
			found = one
		}
	}
	if found != nil {
		return found
	}
	return a.accounts[0]
}

// The app by its company and the number of the app there, which numbers the apps of each company apart
func (a *app) Identity() gateway.Person {
	return gateway.Person{ID: a.accounts[0].corp + ":" + strconv.Itoa(a.accounts[0].agent), Name: "WeCom app", Bot: true}
}

func (a *app) Close() error { return nil }

// A post of WeCom's once it is decrypted
type message struct {
	To           string  `xml:"ToUserName"`
	From         string  `xml:"FromUserName"`
	Created      int64   `xml:"CreateTime"`
	Type         string  `xml:"MsgType"`
	Content      string  `xml:"Content"`
	ID           string  `xml:"MsgId"`
	Media        string  `xml:"MediaId"`
	Format       string  `xml:"Format"`
	Recognition  string  `xml:"Recognition"`
	Title        string  `xml:"Title"`
	Description  string  `xml:"Description"`
	URL          string  `xml:"Url"`
	Latitude     float64 `xml:"Location_X"`
	Longitude    float64 `xml:"Location_Y"`
	Label        string  `xml:"Label"`
	Event        string  `xml:"Event"`
	EventKey     string  `xml:"EventKey"`
	Task         string  `xml:"TaskId"`
	ResponseCode string  `xml:"ResponseCode"`
}

// Takes one post of WeCom's, which is signed with the token of the app it is for and encrypted with that app's key. WeCom checks an
// address before it posts to it by asking for a word back that only the app can decrypt
func (a *app) Posted(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	signature, timestamp, nonce := query.Get("msg_signature"), query.Get("timestamp"), query.Get("nonce")
	if r.Method == http.MethodGet {
		for _, one := range a.accounts {
			if word, err := one.seal.open(signature, timestamp, nonce, query.Get("echostr")); err == nil {
				w.Write(word)
				return
			}
		}
		http.Error(w, "The signature is wrong.", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	var sealed struct {
		Encrypt string `xml:"Encrypt"`
	}
	if err != nil || r.Method != http.MethodPost || xml.Unmarshal(body, &sealed) != nil {
		http.Error(w, "WeCom posts here.", http.StatusBadRequest)
		return
	}
	for _, one := range a.accounts {
		plain, err := one.seal.open(signature, timestamp, nonce, sealed.Encrypt)
		if err != nil {
			continue
		}
		var m message
		if xml.Unmarshal(plain, &m) != nil {
			http.Error(w, "That is not a WeCom post.", http.StatusBadRequest)
			return
		}
		// WeCom posts again what it got no word of within five seconds, so the word goes back before anything is done
		w.Write([]byte("success"))
		a.arrived(one, m)
		return
	}
	a.link.Log().Warn().Msg("A post that none of the WeCom apps signed was turned away")
	http.Error(w, "The signature is wrong.", http.StatusForbidden)
}

// Hands a post to the host: a message as what the user wrote and sent, a tapped choice of a card as a press, and a tapped button of
// the app's menu as what the button carries, as if the user wrote it
func (a *app) arrived(one *account, m message) {
	if m.From == "" {
		return
	}
	a.mu.Lock()
	a.wrote[one.corp+":"+m.From] = one
	a.mu.Unlock()
	created := strconv.FormatInt(m.Created, 10)
	chat := gateway.Chat{ID: m.From, Kind: gateway.Direct, Scope: one.corp}
	from := gateway.Person{ID: m.From, Name: m.From}
	out := gateway.Message{ID: strs.Filled(m.ID, m.From+":"+created), Chat: chat, From: from, Mentioned: true, Time: time.Unix(m.Created, 0)}
	switch strings.ToLower(m.Type) {
	case "text":
		out.Text = strings.TrimSpace(m.Content)
	case "image":
		out.Files = []gateway.File{{Kind: gateway.Image, Name: "image.jpg", ID: one.name + "|" + m.Media}}
	case "voice":
		out.Files = []gateway.File{{Kind: gateway.Voice, Name: "voice." + strs.Filled(strings.ToLower(m.Format), "amr"), ID: one.name + "|" + m.Media}}
		out.Text = strings.TrimSpace(m.Recognition)
	case "video":
		out.Files = []gateway.File{{Kind: gateway.Video, Name: "video.mp4", ID: one.name + "|" + m.Media}}
	case "location":
		out.Text = fmt.Sprintf("[The user shared a place: %s at %v, %v]", m.Label, m.Latitude, m.Longitude)
	case "link":
		out.Text = strings.TrimSpace(fmt.Sprintf("[The user shared a link: %s %s]\n%s", m.Title, m.URL, m.Description))
	case "event":
		if m.EventKey == "" {
			return
		}
		switch strings.ToLower(m.Event) {
		case "template_card_event":
			out.ID = m.Task + ":" + m.EventKey + ":" + created
			out.Press = &gateway.Press{Data: m.EventKey, Message: m.Task, Token: m.ResponseCode}
		case "click":
			out.ID = m.From + ":" + m.EventKey + ":" + created
			out.Text = strings.TrimSpace(m.EventKey)
		default:
			return
		}
	default:
		return
	}
	if out.Text == "" && len(out.Files) == 0 && out.Press == nil {
		return
	}
	a.link.Receive(out)
}

// Acknowledge shows a pressed choice's outcome on the card: the buttons give way to the text, so the card can't be pressed again. A text
// longer than labelLimit is posted in full in the card's chat, split at WeCom's message limit, and the pressed button keeps its label. A
// press answered with no text leaves the card unchanged.
func (a *app) Acknowledge(ctx context.Context, press gateway.Press, text string) error {
	line := strs.Line(text)
	if press.Token == "" || line == "" {
		return nil
	}
	a.mu.Lock()
	posted := a.cards[press.Message]
	a.mu.Unlock()
	one, shown := a.accounts[0], line
	if posted != nil {
		one = posted.one
	}
	long := utf8.RuneCountInString(line) > labelLimit
	if long && posted != nil {
		shown = strs.Filled(posted.labels[press.Data], line)
		for _, part := range gateway.Split(text, appLimit, func(part string) string { return part }, markup.Bytes) {
			if _, err := a.say(ctx, one, posted.chat, "text", map[string]string{"content": part}); err != nil {
				return err
			}
		}
	}
	return a.call(ctx, one, "/cgi-bin/message/update_template_card", nil, map[string]any{"atall": 1, "agentid": one.agent,
		"response_code": press.Token, "button": map[string]string{"replace_name": shown}}, nil)
}

// Reads the bytes of a file a user sent, which WeCom keeps for three days, through the app the user sent it to
func (a *app) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	name, media := "", file.ID
	if at := strings.LastIndex(file.ID, "|"); at >= 0 {
		name, media = file.ID[:at], file.ID[at+1:]
	}
	token, err := a.named(name).token.Get(ctx)
	if err != nil {
		return nil, err
	}
	address := a.api + "/cgi-bin/media/get?" + url.Values{"access_token": {token}, "media_id": {media}}.Encode()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nil, err
	}
	response, err := a.client.Do(request)
	if err != nil {
		return nil, err
	}
	// A file comes as its bytes, and a refusal as JSON that says why
	if response.StatusCode/100 != 2 || strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		said, _ := io.ReadAll(io.LimitReader(response.Body, 2000))
		response.Body.Close()
		var failed status
		json.Unmarshal(said, &failed)
		return nil, fmt.Errorf("WeCom refused the file download: %s.", strs.Filled(failed.Message, response.Status))
	}
	return response.Body, nil
}

// Posts one message to the user the chat is with, through the app
func (a *app) say(ctx context.Context, one *account, chat gateway.Chat, kind string, content any) (string, error) {
	var sent struct {
		ID      string `json:"msgid"`
		Invalid string `json:"invaliduser"`
	}
	body := map[string]any{"touser": chat.ID, "msgtype": kind, "agentid": one.agent, kind: content}
	if err := a.call(ctx, one, "/cgi-bin/message/send", nil, body, &sent); err != nil {
		return "", settled(err)
	}
	if sent.Invalid != "" {
		return "", gateway.Refuse(fmt.Errorf("WeCom knows nobody with the user id %s, or the app may not write to them.", chat.ID))
	}
	return sent.ID, nil
}

// Posts the message through the app the user last wrote to: its text, its choices as a card of buttons, then each file by its kind
// with what the chat is told of one that went as a document though it was of another kind
func (a *app) Send(ctx context.Context, chat gateway.Chat, out gateway.Outgoing) (gateway.Sent, error) {
	one := a.through(chat)
	var sent gateway.Sent
	add := func(id string, err error) error {
		if err == nil {
			sent.IDs = append(sent.IDs, id)
		}
		return err
	}
	if out.Text != "" {
		if err := add(a.say(ctx, one, chat, "text", map[string]string{"content": out.Text})); err != nil {
			return sent, err
		}
	}
	if err := a.choices(ctx, one, chat, out.Buttons, &sent); err != nil {
		return sent, err
	}
	for _, file := range out.Files {
		id, note, err := a.file(ctx, one, chat, file)
		if add(id, err) != nil {
			return sent, err
		}
		if note != "" {
			add(a.say(ctx, one, chat, "text", map[string]string{"content": note}))
		}
	}
	return sent, nil
}

// Posts the choices of a message as cards of buttons, as many to a card as WeCom takes. A choice that opens an address goes as a link,
// since a card's buttons only send back
func (a *app) choices(ctx context.Context, one *account, chat gateway.Chat, rows [][]gateway.Button, sent *gateway.Sent) error {
	var buttons []gateway.Button
	var links []string
	for _, row := range rows {
		for _, button := range row {
			if button.URL != "" {
				links = append(links, button.Label+": "+button.URL)
				continue
			}
			buttons = append(buttons, button)
		}
	}
	for len(buttons) > 0 {
		batch := buttons[:min(len(buttons), mostChoices)]
		buttons = buttons[len(batch):]
		task := "icebath-" + strs.Random(20)
		var list []map[string]any
		labels := map[string]string{}
		for _, button := range batch {
			list = append(list, map[string]any{"text": button.Label, "style": 1, "key": button.Data})
			labels[button.Data] = button.Label
		}
		if _, err := a.say(ctx, one, chat, "template_card", map[string]any{"card_type": "button_interaction", "task_id": task,
			"main_title": map[string]string{"title": "Your answer"}, "button_list": list}); err != nil {
			return err
		}
		a.mu.Lock()
		a.cards[task], a.tasks = &card{one: one, chat: chat, labels: labels}, append(a.tasks, task)
		if len(a.tasks) > mostKnown {
			delete(a.cards, a.tasks[0])
			a.tasks = a.tasks[1:]
		}
		a.mu.Unlock()
		sent.IDs = append(sent.IDs, task)
	}
	// The links are split at WeCom's message limit, like any other text
	for _, part := range gateway.Split(strings.Join(links, "\n"), appLimit, func(part string) string { return part }, markup.Bytes) {
		id, err := a.say(ctx, one, chat, "text", map[string]string{"content": part})
		if err != nil {
			return err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return nil
}

// Uploads a file through the app and posts the message that shows it, with what the chat is told of a file that went as a document
// though it was of another kind. An image, video or voice message past what WeCom takes of its kind goes as a document
func (a *app) file(ctx context.Context, one *account, chat gateway.Chat, file gateway.File) (string, string, error) {
	body, size, err := a.link.Open(ctx, file)
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	if size > fileLimit {
		return "", "", gateway.Refuse(fmt.Errorf("The file is %s, more than the %s WeCom takes.", strs.Size(float64(size)), strs.Size(fileLimit)))
	}
	name := strs.Filled(file.Name, filepath.Base(file.Path), "file")
	kind := "file"
	switch {
	case (file.Kind == gateway.Image || file.Kind == gateway.Sticker || file.Kind == gateway.Animation) && size <= imageLimit:
		kind = "image"
	case file.Kind == gateway.Video && size <= videoLimit && strings.EqualFold(filepath.Ext(name), ".mp4"):
		kind = "video"
	case file.Kind == gateway.Voice && size <= voiceLimit && strings.EqualFold(filepath.Ext(name), ".amr"):
		kind = "voice"
	}
	token, err := one.token.Get(ctx)
	if err != nil {
		return "", "", err
	}
	var uploaded struct {
		status
		Media string `json:"media_id"`
	}
	uploading, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	address := a.api + "/cgi-bin/media/upload?" + url.Values{"access_token": {token}, "type": {kind}}.Encode()
	if err := wire.Form(uploading, a.client, address, nil, nil, []wire.Part{{Field: "media", Name: name, Body: body}}, &uploaded); err != nil {
		return "", "", err
	}
	if uploaded.Code != 0 || uploaded.Media == "" {
		return "", "", gateway.Refuse(fmt.Errorf("WeCom would not take the file: %s.", strs.Filled(uploaded.Message, strconv.Itoa(uploaded.Code))))
	}
	id, err := a.say(ctx, one, chat, kind, map[string]string{"media_id": uploaded.Media})
	return id, demoted(file, name, kind, size), err
}
