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

// maxPost bounds incoming WeCom callback HTTP request bodies.
const maxPost = 1 << 20

// callLimit bounds WeCom REST API request duration.
const callLimit = 60 * time.Second

// staleToken lists WeCom error codes indicating an expired or invalid access_token.
var staleToken = map[int]bool{40001: true, 40014: true, 42001: true}

// mostChoices is WeCom's 6-button limit per template card; labelLimit caps button label and replacement text length.
const (
	mostChoices = 6
	labelLimit  = 30
)

// card tracks the app account, target chat, and button labels for a sent template card.
type card struct {
	one    *account
	chat   gateway.Chat
	labels map[string]string
}

// setup holds raw configuration credentials for a WeCom callback app.
type setup struct {
	name, corp, secret, agent, token, key string
}

// declared returns all fully configured WeCom callback apps (primary app first, followed by named Apps entries).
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

// called returns the user-facing app label and settings location for error messages.
func (s setup) called() (string, string) {
	if s.name == "" {
		return "the WeCom app", "/settings wecom app"
	}
	return "the WeCom app " + s.name, "Additional apps in /settings wecom app"
}

// account represents a validated WeCom callback app with its crypto seal and access_token provider.
type account struct {
	name, corp string
	agent      int
	seal       *seal
	token      *wire.Token
}

// app manages one or more WeCom callback apps sharing a single HTTP webhook endpoint.
type app struct {
	link     *gateway.Link
	api      string
	client   *http.Client
	address  string
	accounts []*account

	mu sync.Mutex
	// wrote tracks the last app each user messaged, keyed by "corp:user".
	wrote map[string]*account
	// cards tracks active template_card submissions by task_id, evicted oldest-first.
	cards map[string]*card
	tasks []string
}

// connectApp authenticates all configured WeCom callback apps and starts the webhook HTTP listener.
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
		return nil, errors.New("No WeCom app is fully configured. Fill in the organization ID, app secret, agent ID, token, and " +
			"encryption key in /settings wecom app.")
	}
	path := cfg.GetString(wecomconfig.Path)
	mux := http.NewServeMux()
	mux.HandleFunc(path, a.Posted)
	// Health endpoint for tunnels or reverse proxies.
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
	link.ServedOwn(a.address, path)
	return a, nil
}

// signed validates s, initializes its AES/SHA1 seal, and verifies its initial access_token.
func (a *app) signed(ctx context.Context, s setup) (*account, error) {
	called, where := s.called()
	one := &account{name: s.name, corp: s.corp}
	var err error
	if one.agent, err = strconv.Atoi(s.agent); err != nil {
		return nil, fmt.Errorf("Invalid agent ID for %s: expected an integer. Check it in %s.", called, where)
	}
	if one.seal, err = newSeal(s.token, s.key, s.corp); err != nil {
		return nil, fmt.Errorf("Invalid encoding key for %s: expected 43 base64 characters. Check it in %s.", called, where)
	}
	one.token = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) { return a.signIn(ctx, s.corp, s.secret) }}
	if _, err := one.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*refusal](err); ok {
			return nil, fmt.Errorf("WeCom rejected the organization ID and secret for %s: %s. Check them in %s.", called, failed.message, where)
		}
		return nil, fmt.Errorf("Failed to reach WeCom to authenticate %s: %w", called, err)
	}
	return one, nil
}

// status decodes WeCom's standard errcode/errmsg JSON fields.
type status struct {
	Code    int    `json:"errcode"`
	Message string `json:"errmsg"`
}

// signIn requests an access_token for corp and secret.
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

// call invokes a WeCom REST API endpoint for one, refreshing the access_token once on expiration codes.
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

// named returns the account matching name, falling back to the primary account.
func (a *app) named(name string) *account {
	for _, one := range a.accounts {
		if one.name == name {
			return one
		}
	}
	return a.accounts[0]
}

// through selects the outbound account for chat: preferring the last app messaged in chat.Scope,
// then matching corp, then unambiguous last-messaged app, and finally the primary account.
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

// Identity returns the primary WeCom app identity.
func (a *app) Identity() gateway.Person {
	return gateway.Person{ID: a.accounts[0].corp + ":" + strconv.Itoa(a.accounts[0].agent), Name: "WeCom app", Bot: true}
}

func (a *app) Close() error { return nil }

// message decodes a decrypted WeCom callback XML payload.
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

// Posted handles WeCom callback URL verification (GET) and encrypted event/message deliveries (POST).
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
		http.Error(w, "Invalid WeCom signature.", http.StatusForbidden)
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	var sealed struct {
		Encrypt string `xml:"Encrypt"`
	}
	if err != nil || r.Method != http.MethodPost || xml.Unmarshal(body, &sealed) != nil {
		http.Error(w, "Invalid WeCom callback request.", http.StatusBadRequest)
		return
	}
	for _, one := range a.accounts {
		plain, err := one.seal.open(signature, timestamp, nonce, sealed.Encrypt)
		if err != nil {
			continue
		}
		var m message
		if xml.Unmarshal(plain, &m) != nil {
			http.Error(w, "Invalid WeCom XML payload.", http.StatusBadRequest)
			return
		}
		// Acknowledge within WeCom's 5-second timeout before dispatching.
		w.Write([]byte("success"))
		a.arrived(one, m)
		return
	}
	a.link.Log().Warn().Msg("Rejected WeCom callback with unknown signature or key")
	http.Error(w, "Invalid WeCom signature.", http.StatusForbidden)
}

// arrived translates a decrypted WeCom message or event into a gateway.Message for the host.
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
		out.Text = fmt.Sprintf("[The user shared a location: %s at %v, %v]", m.Label, m.Latitude, m.Longitude)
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

// Acknowledge updates a template card button label after a press, posting longer text separately in chat.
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

// Fetch downloads an incoming WeCom temporary media file through the account that received it.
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
	// Errors return JSON bodies rather than raw media bytes.
	if response.StatusCode/100 != 2 || strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		said, _ := io.ReadAll(io.LimitReader(response.Body, 2000))
		response.Body.Close()
		var failed status
		json.Unmarshal(said, &failed)
		return nil, fmt.Errorf("WeCom rejected the file download: %s.", strs.Filled(failed.Message, response.Status))
	}
	return response.Body, nil
}

// say sends a single typed message to chat.ID through account one.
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
		// A person the app cannot see is lost for good, so scheduled deliveries stop trying them until they are reached again.
		return "", gateway.RefuseGone(fmt.Errorf("WeCom user %s is unknown or outside the app's visibility scope.", chat.ID))
	}
	return sent.ID, nil
}

// Send posts text, template card buttons, and attachments through the active WeCom app for chat.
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

// choices sends action buttons as button_interaction template cards and URL buttons as plain links.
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
	// Split URL button links to respect appLimit.
	for _, part := range gateway.Split(strings.Join(links, "\n"), appLimit, func(part string) string { return part }, markup.Bytes) {
		id, err := a.say(ctx, one, chat, "text", map[string]string{"content": part})
		if err != nil {
			return err
		}
		sent.IDs = append(sent.IDs, id)
	}
	return nil
}

// file uploads and sends a media attachment, falling back to generic "file" when size/format limits require demotion.
func (a *app) file(ctx context.Context, one *account, chat gateway.Chat, file gateway.File) (string, string, error) {
	body, size, err := a.link.Open(ctx, file)
	if err != nil {
		return "", "", err
	}
	defer body.Close()
	if size > fileLimit {
		return "", "", gateway.Refuse(fmt.Errorf("File is %s, exceeding WeCom's %s limit.", strs.Size(float64(size)), strs.Size(fileLimit)))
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
		return "", "", gateway.Refuse(fmt.Errorf("WeCom rejected the file upload: %s.", strs.Filled(uploaded.Message, strconv.Itoa(uploaded.Code))))
	}
	id, err := a.say(ctx, one, chat, kind, map[string]string{"media_id": uploaded.Media})
	return id, demoted(file, name, kind, size), err
}

// Confidential reports that a direct chat here reaches only the person in it (a message from one member of the corp), so /login may post a sign-in link and code
// there.
func (a *app) Confidential(chat gateway.Chat) bool { return chat.Kind == gateway.Direct }
