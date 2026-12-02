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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	"github.com/nickheyer/icebath/v2/internal/gateway/wire"
	teamsconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/teams/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most a message holds, in bytes, under the limit Teams puts on a whole post
const messageLimit = 20000

// Longest a call of a service of Microsoft's may take
const callLimit = 60 * time.Second

// Largest post of Teams' that is read
const maxPost = 4 << 20

// Who signs the posts of Teams, the app of Microsoft's that posts for Agent 365, and how many organisations' keys are kept at once
const (
	frameworkIssuer = "https://api.botframework.com"
	agentPlatform   = "5a807f24-c9de-44ee-a3a7-329e88a00ffc"
	mostTenants     = 100
)

// How many of the bot's own messages are remembered, so an answer to one is known as such
const mostSent = 500

// Hosts of Microsoft's that the bot's token is sent to
var serviceHosts = []string{"smba.trafficmanager.net", "smba.infra.gov.teams.microsoft.us"}

const hint = "You are in Microsoft Teams. Markdown is shown: bold, italic, struck text, links, lists, quotes, code and blocks of code; " +
	"headings become bold lines and tables are shown as a block of plain text. To send a file, put MEDIA:/absolute/path on a line of " +
	"its own: images show in the chat, and other files are offered to the person in a chat with one person and put into the files of " +
	"a channel."

// Markdown as Teams shows it, which reads Markdown itself and has neither headings nor tables: a heading is a bold line, a table a
// block of plain text, and everything else goes as it was written
var dialect = markup.Dialect{Markdown: true, Heading: func(_ int, text string) string { return "**" + text + "**" }}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    teamsconfig.Name,
		Title:   "Teams",
		About:   "A bot of yours in Microsoft Teams",
		Limit:   messageLimit,
		Measure: markup.Bytes,
		Render:  func(markdown string) string { return markup.Render(markdown, dialect) },
		Buttons: true,
		Hint:    hint,
		// A chat of Teams has a colon in its id, so the thread of an address is the number after its last colon, which is the id of
		// the message a thread of a channel hangs under
		Address: func(address string) gateway.Chat {
			at := strings.LastIndexByte(address, ':')
			if at > 0 && at < len(address)-1 && strings.Trim(address[at+1:], "0123456789") == "" && strings.Contains(address[:at], ":") {
				return gateway.Chat{ID: strings.TrimSpace(address[:at]), Thread: address[at+1:]}
			}
			return gateway.Chat{ID: strings.TrimSpace(address)}
		},
		Access: teamsconfig.Shape,
		Ready: func(cfg *config.Config) bool {
			return strings.TrimSpace(cfg.GetString(teamsconfig.ClientID)) != "" && strings.TrimSpace(cfg.GetString(teamsconfig.ClientSecret)) != ""
		},
		Connect: connect,
		// The bot's app registration, which Microsoft Graph takes too where the organisation granted it Graph's permissions
		SignIn: func(cfg *config.Config) (gateway.SignIn, bool) {
			client, secret := strings.TrimSpace(cfg.GetString(teamsconfig.ClientID)), strings.TrimSpace(cfg.GetString(teamsconfig.ClientSecret))
			if client == "" || secret == "" {
				return gateway.SignIn{}, false
			}
			return gateway.SignIn{Provider: "microsoft", Tenant: strings.TrimSpace(cfg.GetString(teamsconfig.TenantID)), Client: client,
				Secret: secret, Login: strs.Filled(strings.TrimSpace(cfg.GetString(teamsconfig.LoginURL)), teamsconfig.DefaultLoginURL)}, true
		},
	})
}

// A chat the bot heard from, with what it takes to write there
type conversation struct {
	// Address of the service the chat is written through
	Service string `json:"service"`
	Kind    string `json:"kind"`
	Title   string `json:"title,omitempty"`
	// Organisation the chat is in, and for a channel the team it belongs to
	Tenant string `json:"tenant,omitempty"`
	Team   string `json:"team,omitempty"`
	// For a person named by the id of their organisation's, the chat that was opened with them
	Opened string `json:"opened,omitempty"`
}

// A profile's bot in Teams
type bot struct {
	link                      *gateway.Link
	app, secret, tenant       string
	login, service, graphBase string
	client                    *http.Client
	// Token the bot writes with, and the one it puts files into the folders of channels with
	token, graph *wire.Token
	// Keys Teams signs its posts with, and those of the organisations whose posts come through Agent 365
	keys    *wire.Keys
	address string

	mu      sync.Mutex
	tenants map[string]*wire.Keys
	order   []string
	// Chats the bot heard from, kept in the profile's folder so they can be written to after a restart
	chats map[string]conversation
	// What Teams calls the bot, learned from the posts it gets
	name string
	// The bot's own messages of late
	sent  map[string]bool
	sends []string
	// Files offered to a person that wait for their yes, by the word the offer carries
	offers map[string]offer
}

// Signs the bot in, which says whether Microsoft takes the app's secret, and takes Teams' posts on the address the settings name
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, app: strings.TrimSpace(cfg.GetString(teamsconfig.ClientID)),
		secret:    strings.TrimSpace(cfg.GetString(teamsconfig.ClientSecret)),
		tenant:    strings.TrimSpace(cfg.GetString(teamsconfig.TenantID)),
		login:     strings.TrimRight(strs.Filled(cfg.GetString(teamsconfig.LoginURL), teamsconfig.DefaultLoginURL), "/"),
		service:   strs.Filled(cfg.GetString(teamsconfig.ServiceURL), teamsconfig.DefaultServiceURL),
		graphBase: strings.TrimRight(strs.Filled(cfg.GetString(teamsconfig.GraphURL), teamsconfig.DefaultGraphURL), "/"),
		client:    link.Client(0), tenants: map[string]*wire.Keys{}, chats: map[string]conversation{}, sent: map[string]bool{},
		offers: map[string]offer{}}
	b.keys = &wire.Keys{URL: strs.Filled(cfg.GetString(teamsconfig.KeysURL), teamsconfig.DefaultKeysURL), Client: b.client}
	b.token = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		return b.signIn(ctx, strs.Filled(b.tenant, "botframework.com"), "https://api.botframework.com/.default")
	}}
	b.graph = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		if b.tenant == "" {
			return "", 0, errors.New("The bot names no organisation to sign in to for files. Set Organisation in /settings teams.")
		}
		return b.signIn(ctx, b.tenant, "https://graph.microsoft.com/.default")
	}}
	if _, err := b.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusUnauthorized ||
			failed.Status == http.StatusBadRequest) {
			return nil, fmt.Errorf("Microsoft does not take the bot's app id and client secret: %s. Check them in /settings teams.", said(failed))
		}
		return nil, fmt.Errorf("Microsoft can't be reached to sign the bot in: %w. Check that this computer reaches the internet.", err)
	}
	if data, err := os.ReadFile(b.chatsPath()); err == nil {
		json.Unmarshal(data, &b.chats)
	}
	b.sweep()
	mux := http.NewServeMux()
	mux.HandleFunc(strs.Filled(cfg.GetString(teamsconfig.WebhookPath), "/api/messages"), b.Posted)
	var err error
	if b.address, err = link.Serve(cfg.GetString(teamsconfig.WebhookListen), link.Written(teamsconfig.WebhookListen), mux); err != nil {
		return nil, err
	}
	return b, nil
}

// What Microsoft said went wrong, in its own words where it gave any
func said(failed *wire.Error) string {
	var body struct {
		Description string `json:"error_description"`
		Error       any    `json:"error"`
		Message     string `json:"message"`
	}
	json.Unmarshal([]byte(failed.Body), &body)
	if inner, ok := body.Error.(map[string]any); ok {
		if message, _ := inner["message"].(string); message != "" {
			return strs.Line(message)
		}
	}
	text, _ := body.Error.(string)
	return strs.Line(strs.Filled(body.Description, body.Message, text, failed.Error()))
}

// Asks Microsoft for a token of the app in the organisation, good for the service the scope names
func (b *bot) signIn(ctx context.Context, tenant, scope string) (string, time.Duration, error) {
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {b.app}, "client_secret": {b.secret}, "scope": {scope}}
	ctx, cancel := context.WithTimeout(ctx, callLimit)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, b.login+"/"+url.PathEscape(tenant)+"/oauth2/v2.0/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", 0, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var granted struct {
		Token   string `json:"access_token"`
		Seconds int    `json:"expires_in"`
	}
	if err := wire.Do(b.client, request, &granted); err != nil {
		return "", 0, err
	}
	return granted.Token, time.Duration(granted.Seconds) * time.Second, nil
}

// File of the profile the chats the bot heard from are kept in
func (b *bot) chatsPath() string {
	return filepath.Join(b.link.Folder(), "conversations.json")
}

func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: "28:" + b.app, Name: strs.Filled(b.name, "Teams bot"), Bot: true}
}

func (b *bot) Close() error { return nil }

// Whether an address is one the bot's token may be sent to: a service of Microsoft's over https, or the service the settings name
func (b *bot) trusted(address string) bool {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Host == "" {
		return false
	}
	if own, err := url.Parse(b.service); err == nil && strings.EqualFold(own.Host, parsed.Host) && own.Scheme == parsed.Scheme {
		return true
	}
	if parsed.Scheme != "https" || parsed.Port() != "" && parsed.Port() != "443" {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	for _, known := range serviceHosts {
		if host == known {
			return true
		}
	}
	return false
}

// Checks the token a post carries: signed by Teams for this bot and the service the post names, or by an organisation's own sign-in
// for Agent 365
func (b *bot) admit(ctx context.Context, token, service string) error {
	if token == "" {
		return errors.New("the post carries no token")
	}
	// Who the token says signed it tells whose keys it is checked with, and nothing more
	unverified := wire.Peek(token)
	issuer, tenant := unverified.Text("iss"), unverified.Text("tid")
	audiences := []string{b.app, "api://" + b.app, "api://botid-" + b.app}
	if tenant != "" && (issuer == b.login+"/"+tenant+"/v2.0" || issuer == "https://sts.windows.net/"+tenant+"/") {
		claims, err := b.tenantKeys(tenant).Verify(ctx, token)
		if err != nil {
			return err
		}
		caller := strs.Filled(claims.Text("azp"), claims.Text("appid"))
		if !claims.For(audiences...) || !strings.EqualFold(caller, agentPlatform) {
			return errors.New("the token is of an app that may not post here")
		}
		return nil
	}
	claims, err := b.keys.Verify(ctx, token)
	if err != nil {
		return err
	}
	if claims.Text("iss") != frameworkIssuer || !claims.For(audiences...) {
		return errors.New("the token is not Teams' for this bot")
	}
	if strings.TrimRight(claims.Text("serviceurl"), "/") != strings.TrimRight(service, "/") {
		return errors.New("the token is for another service than the post names")
	}
	return nil
}

// The keys an organisation signs with, those of the organisation heard from longest ago dropped past a hundred
func (b *bot) tenantKeys(tenant string) *wire.Keys {
	b.mu.Lock()
	defer b.mu.Unlock()
	if keys := b.tenants[tenant]; keys != nil {
		return keys
	}
	keys := &wire.Keys{URL: b.login + "/" + url.PathEscape(tenant) + "/discovery/v2.0/keys", Client: b.client}
	b.tenants[tenant] = keys
	if b.order = append(b.order, tenant); len(b.order) > mostTenants {
		delete(b.tenants, b.order[0])
		b.order = b.order[1:]
	}
	return keys
}

// One thing Teams tells the bot of
type activity struct {
	Type       string `json:"type"`
	ID         string `json:"id"`
	Name       string `json:"name"`
	Timestamp  string `json:"timestamp"`
	ServiceURL string `json:"serviceUrl"`
	Text       string `json:"text"`
	ReplyTo    string `json:"replyToId"`
	From       struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Object string `json:"aadObjectId"`
		Role   string `json:"role"`
	} `json:"from"`
	Recipient struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"recipient"`
	Conversation struct {
		ID     string `json:"id"`
		Name   string `json:"name"`
		Kind   string `json:"conversationType"`
		Tenant string `json:"tenantId"`
	} `json:"conversation"`
	ChannelData struct {
		Team struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"team"`
		Channel struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"channel"`
		Tenant struct {
			ID string `json:"id"`
		} `json:"tenant"`
	} `json:"channelData"`
	Entities []struct {
		Type      string `json:"type"`
		Text      string `json:"text"`
		Mentioned struct {
			ID string `json:"id"`
		} `json:"mentioned"`
	} `json:"entities"`
	Attachments []struct {
		ContentType string          `json:"contentType"`
		ContentURL  string          `json:"contentUrl"`
		Name        string          `json:"name"`
		Content     json.RawMessage `json:"content"`
	} `json:"attachments"`
	Value json.RawMessage `json:"value"`
}

// Takes one post of Teams', which must carry a token Microsoft signed for this bot, and answers the kinds of post that wait for an answer
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	var a activity
	if err != nil || r.Method != http.MethodPost || json.Unmarshal(body, &a) != nil {
		http.Error(w, "Teams posts here.", http.StatusBadRequest)
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	if err := b.admit(r.Context(), token, a.ServiceURL); err != nil {
		b.link.Log().Warn().Err(err).Msg("A post that was not Teams' was turned away")
		http.Error(w, "The token is not Teams' for this bot.", http.StatusUnauthorized)
		return
	}
	if !b.trusted(a.ServiceURL) {
		b.link.Log().Warn().Str("service", a.ServiceURL).Msg("A post that names a service of nobody known was turned away")
		http.Error(w, "The service is not one of Microsoft's.", http.StatusForbidden)
		return
	}
	b.learn(a)
	answer := b.arrived(a)
	// A pressed choice of a card waits for a line to show the person; every other post only for word that it arrived
	if a.Type != "invoke" || a.Name != "adaptiveCard/action" {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"statusCode": 200, "type": "application/vnd.microsoft.activity.message", "value": answer})
}

// The chat a post came from: its id without the message a thread hangs under, and that message
func place(a activity) gateway.Chat {
	id, thread, _ := strings.Cut(a.Conversation.ID, ";messageid=")
	out := gateway.Chat{ID: id, Kind: gateway.Direct, Title: a.Conversation.Name}
	switch a.Conversation.Kind {
	case "groupChat":
		out.Kind = gateway.Group
	case "channel":
		out.Kind, out.Thread = gateway.Channel, thread
		out.Title = strings.TrimSpace(strs.Filled(a.ChannelData.Team.Name, a.Conversation.Name) + " " + a.ChannelData.Channel.Name)
	}
	return out
}

// Remembers the chat a post came from and what Teams calls the bot there
func (b *bot) learn(a activity) {
	if a.Conversation.ID == "" {
		return
	}
	chat := place(a)
	b.mu.Lock()
	// A post that leaves out what an earlier one said of the chat takes nothing of it away
	before := b.chats[chat.ID]
	known := conversation{Service: a.ServiceURL, Kind: chat.Kind, Title: strs.Filled(chat.Title, before.Title),
		Team: strs.Filled(a.ChannelData.Team.ID, before.Team), Tenant: strs.Filled(a.Conversation.Tenant, a.ChannelData.Tenant.ID, before.Tenant),
		Opened: before.Opened}
	b.name = strs.Filled(a.Recipient.Name, b.name)
	changed := before != known
	b.chats[chat.ID] = known
	var data []byte
	if changed {
		data, _ = json.MarshalIndent(b.chats, "", "  ")
	}
	b.mu.Unlock()
	if changed {
		if err := fsx.Write(b.chatsPath(), data, 0o600); err != nil {
			b.link.Log().Warn().Err(err).Msg("The chats of Teams could not be kept")
		}
	}
}

// Names of the bot in a message, as Teams writes them
var atTag = regexp.MustCompile(`(?s)<at[^>]*>.*?</at>`)

// What a pressed choice of a card carries
type pressed struct {
	Data   string `json:"icebath"`
	Action struct {
		Data struct {
			Data string `json:"icebath"`
		} `json:"data"`
	} `json:"action"`
}

// Hands a post to the host: a message as what the person wrote and sent, a pressed choice as a press, and a yes or no to a file the bot
// offered as the file sent or taken back. What it gives is the line Teams shows the person for a post that waits for an answer
func (b *bot) arrived(a activity) string {
	chat := place(a)
	from := gateway.Person{ID: strs.Filled(a.From.Object, a.From.ID), Name: a.From.Name, Aliases: []string{a.From.ID}, Bot: a.From.Role == "bot"}
	own := map[string]bool{b.app: true, "28:" + b.app: true, a.Recipient.ID: true}
	if own[a.From.ID] {
		return ""
	}
	var press pressed
	json.Unmarshal(a.Value, &press)
	switch {
	case a.Type == "invoke" && a.Name == "fileConsent/invoke":
		go b.consented(a)
		return ""
	case a.Type == "invoke" && a.Name == "adaptiveCard/action", a.Type == "message" && strs.Filled(press.Data, press.Action.Data.Data) != "":
		data := strs.Filled(press.Data, press.Action.Data.Data)
		if data == "" {
			return "That choice is no longer open."
		}
		b.link.Receive(gateway.Message{ID: strs.Filled(a.ID, strs.Random(12)), Chat: chat, From: from,
			Press: &gateway.Press{Data: data, Message: a.ReplyTo}})
		return "Got it."
	case a.Type == "messageDelete":
		// A message its writer took back is one that is gone
		if a.ID != "" {
			b.link.Receive(gateway.Message{ID: a.ID, Chat: chat, From: from, Withdrawn: true})
		}
		return ""
	case a.Type != "message" && a.Type != "messageUpdate":
		return ""
	}
	// A message its writer changed, or put back after taking it back, comes as it stands now under the id it had
	out := gateway.Message{ID: a.ID, Chat: chat, From: from, Mentioned: chat.Kind == gateway.Direct, Edited: a.Type == "messageUpdate"}
	out.Time, _ = time.Parse(time.RFC3339, a.Timestamp)
	text := a.Text
	for _, entity := range a.Entities {
		if entity.Type != "mention" {
			continue
		}
		if own[entity.Mentioned.ID] {
			out.Mentioned = true
			// The name that calls the bot is no part of what the person asks
			text = strings.ReplaceAll(text, entity.Text, "")
		} else if strings.HasPrefix(entity.Mentioned.ID, "28:") {
			out.Others = true
		}
	}
	out.Others = out.Others && !out.Mentioned
	// A name of someone else stays in the text as the name alone
	out.Text = strings.TrimSpace(atTag.ReplaceAllStringFunc(text, func(tag string) string {
		open := strings.IndexByte(tag, '>')
		return "@" + strings.TrimSuffix(tag[open+1:], "</at>")
	}))
	if a.ReplyTo != "" {
		b.mu.Lock()
		mine := b.sent[a.ReplyTo]
		b.mu.Unlock()
		out.Reply = &gateway.Quote{ID: a.ReplyTo, Own: mine}
		out.Mentioned = out.Mentioned || mine
	}
	for _, attachment := range a.Attachments {
		kind := strings.ToLower(attachment.ContentType)
		switch {
		case kind == "application/vnd.microsoft.teams.file.download.info":
			var info struct {
				URL  string `json:"downloadUrl"`
				Type string `json:"fileType"`
			}
			json.Unmarshal(attachment.Content, &info)
			if info.URL == "" {
				continue
			}
			name := strs.Filled(attachment.Name, strings.TrimSuffix("document."+strings.TrimLeft(info.Type, "."), "."))
			out.Files = append(out.Files, gateway.File{Kind: gateway.KindOf(name), Name: name, URL: info.URL})
		case strings.HasPrefix(kind, "application/vnd.microsoft.card"), attachment.ContentURL == "":
			// The message over again as a page, or a card, neither of which is a file
		default:
			file := gateway.File{Kind: gateway.KindOf(attachment.Name), Name: attachment.Name, MIME: attachment.ContentType, URL: attachment.ContentURL}
			if family, _, _ := strings.Cut(kind, "/"); family == "image" {
				file.Kind = gateway.Image
			}
			// A file kept by the service is read with the bot's token, which the host has none of
			if b.trusted(attachment.ContentURL) {
				file.ID = attachment.ContentURL
			}
			out.Files = append(out.Files, file)
		}
	}
	if out.Text == "" && len(out.Files) == 0 {
		return ""
	}
	b.link.Receive(out)
	return ""
}

// Reads the bytes of a file a person sent that the service keeps, which hands it out for the bot's token
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	if !b.trusted(file.ID) {
		return nil, errors.New("The file is kept somewhere the bot's token may not be sent.")
	}
	token, err := b.token.Get(ctx)
	if err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, file.ID, nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	response, err := b.client.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode/100 != 2 {
		response.Body.Close()
		return nil, fmt.Errorf("Teams answered %s for the file.", response.Status)
	}
	return response.Body, nil
}

// What the bot knows of a chat it heard from, or of the person the id of their organisation's names
func (b *bot) Describe(_ context.Context, id string) (gateway.Chat, error) {
	b.mu.Lock()
	known, ok := b.chats[id]
	b.mu.Unlock()
	if !ok {
		return gateway.Chat{ID: id, Kind: gateway.Direct}, nil
	}
	return gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title, Scope: known.Team}, nil
}

// The chats the bot heard from
func (b *bot) Chats(context.Context) ([]gateway.Chat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]gateway.Chat, 0, len(b.chats))
	for id, known := range b.chats {
		out = append(out, gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title})
	}
	return out, nil
}
