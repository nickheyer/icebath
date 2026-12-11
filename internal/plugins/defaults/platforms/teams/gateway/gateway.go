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

// messageLimit caps a single Teams message below Teams' documented 28 KB limit; longer replies are split by the host.
const messageLimit = 20000

// callLimit bounds the duration of a Microsoft API request.
const callLimit = 60 * time.Second

// maxPost bounds the incoming Teams webhook request body size.
const maxPost = 4 << 20

// Bot Framework token issuer, Agent 365 caller app ID, and max cached tenant JWKS sets.
const (
	frameworkIssuer = "https://api.botframework.com"
	agentPlatform   = "5a807f24-c9de-44ee-a3a7-329e88a00ffc"
	mostTenants     = 100
)

// mostSent bounds the recent outgoing activity IDs remembered for reply-mention detection.
const mostSent = 500

// serviceHosts lists Microsoft Bot Framework service hosts allowed to receive the bot's bearer token.
var serviceHosts = []string{"smba.trafficmanager.net", "smba.infra.gov.teams.microsoft.us"}

const hint = "You are in Microsoft Teams. Markdown is supported: bold, italic, strikethrough, links, lists, quotes, inline code, and code blocks. " +
	"Headings render as bold lines and tables render as plain text blocks. To send a file, put MEDIA:/absolute/path on its own " +
	"line: images display inline, and other files are offered via consent in direct chats or uploaded to channel files."

// dialect formats Markdown for Teams, turning headings into bold lines and tables into plain text blocks.
var dialect = markup.Dialect{Markdown: true, Heading: func(_ int, text string) string { return "**" + text + "**" }}

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:    teamsconfig.Name,
		Title:   "Teams",
		About:   "Your Microsoft Teams bot",
		Limit:   messageLimit,
		Measure: markup.Bytes,
		Render:  func(markdown string) string { return markup.Render(markdown, dialect) },
		Buttons: true,
		Hint:    hint,
		// Channel thread addresses append :<rootMessageID> after the conversation ID, which itself contains colons.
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
		// Expose the app credentials so Microsoft Graph integrations can reuse them when tenant permissions allow.
		SignIn: func(cfg *config.Config) (gateway.SignIn, bool) {
			client, secret := strings.TrimSpace(cfg.GetString(teamsconfig.ClientID)), strings.TrimSpace(cfg.GetString(teamsconfig.ClientSecret))
			if client == "" || secret == "" {
				return gateway.SignIn{}, false
			}
			return gateway.SignIn{Provider: "microsoft", Tenant: strings.TrimSpace(cfg.GetString(teamsconfig.TenantID)), Client: client,
				Secret: secret, Login: strings.TrimSpace(cfg.GetString(teamsconfig.LoginURL))}, true
		},
	})
}

// conversation stores metadata for a seen Teams chat so outbound messages survive restarts.
type conversation struct {
	Service string `json:"service"`
	Kind    string `json:"kind"`
	Title   string `json:"title,omitempty"`
	Tenant  string `json:"tenant,omitempty"`
	Team    string `json:"team,omitempty"`
	// Opened stores the 1:1 conversation ID created for a user referenced by AAD object ID.
	Opened string `json:"opened,omitempty"`
}

// bot manages a profile's Microsoft Teams Bot Framework connection.
type bot struct {
	link                      *gateway.Link
	app, secret, tenant       string
	login, service, graphBase string
	client                    *http.Client
	// Bearer token providers for Bot Framework and Microsoft Graph.
	token, graph *wire.Token
	// JWKS verifier for Bot Framework tokens; tenant-specific keys are cached for Agent 365 requests.
	keys    *wire.Keys
	address string

	mu      sync.Mutex
	tenants map[string]*wire.Keys
	order   []string
	// Known conversations persisted in the profile directory.
	chats map[string]conversation
	// Bot display name learned from incoming activities.
	name string
	// Recent outgoing activity IDs for detecting replies to the bot.
	sent  map[string]bool
	sends []string
	// Pending direct-chat file consent offers keyed by offer token.
	offers map[string]offer
}

// connect authenticates the Teams bot, loads saved conversations, and starts the webhook listener.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	cfg := link.Config
	b := &bot{link: link, app: strings.TrimSpace(cfg.GetString(teamsconfig.ClientID)),
		secret:    strings.TrimSpace(cfg.GetString(teamsconfig.ClientSecret)),
		tenant:    strings.TrimSpace(cfg.GetString(teamsconfig.TenantID)),
		login:     strings.TrimRight(cfg.GetString(teamsconfig.LoginURL), "/"),
		service:   cfg.GetString(teamsconfig.ServiceURL),
		graphBase: strings.TrimRight(cfg.GetString(teamsconfig.GraphURL), "/"),
		client:    link.Client(0), tenants: map[string]*wire.Keys{}, chats: map[string]conversation{}, sent: map[string]bool{},
		offers: map[string]offer{}}
	b.keys = &wire.Keys{URL: cfg.GetString(teamsconfig.KeysURL), Client: b.client}
	b.token = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		return b.signIn(ctx, strs.Filled(b.tenant, "botframework.com"), "https://api.botframework.com/.default")
	}}
	b.graph = &wire.Token{Fetch: func(ctx context.Context) (string, time.Duration, error) {
		if b.tenant == "" {
			return "", 0, errors.New("No tenant ID is configured for file uploads. Set Tenant ID in /settings teams.")
		}
		return b.signIn(ctx, b.tenant, "https://graph.microsoft.com/.default")
	}}
	if _, err := b.token.Get(ctx); err != nil {
		if failed, ok := errors.AsType[*wire.Error](err); ok && (failed.Status == http.StatusUnauthorized ||
			failed.Status == http.StatusBadRequest) {
			return nil, fmt.Errorf("Microsoft rejected the bot app ID and client secret: %s. Check them in /settings teams.", errorMessage(failed))
		}
		return nil, fmt.Errorf("Cannot reach Microsoft to sign in: %w. Check your internet connection.", err)
	}
	if data, err := os.ReadFile(b.chatsPath()); err == nil {
		json.Unmarshal(data, &b.chats)
	}
	b.sweep()
	mux := http.NewServeMux()
	mux.HandleFunc(cfg.GetString(teamsconfig.WebhookPath), b.Posted)
	// Without a listener of its own, or when another profile already holds its address, the bot is served on the shared webhook
	// listener under /p/<profile>/.
	var err error
	switch b.address, err = link.Serve(cfg.GetString(teamsconfig.WebhookListen), link.Written(teamsconfig.WebhookListen), mux); {
	case err != nil:
		prefix := link.Publish(mux)
		if prefix == "" {
			return nil, err
		}
		link.Served(prefix + cfg.GetString(teamsconfig.WebhookPath))
		link.Tell(fmt.Sprintf("%v. Teams messages are served on the shared webhook listener instead. Point the bot's messaging "+
			"endpoint at the address /platforms shows.", strings.TrimRight(err.Error(), ".")))
	case b.address == "":
		if prefix := link.Publish(mux); prefix != "" {
			link.Served(prefix + cfg.GetString(teamsconfig.WebhookPath))
			link.Log().Info().
				Msg("Teams messages are served on the shared webhook listener; point the bot's messaging URL at the address /platforms shows")
		}
	default:
		link.ServedOwn(b.address, cfg.GetString(teamsconfig.WebhookPath))
	}
	return b, nil
}

// errorMessage extracts a human-readable error message from a Microsoft OAuth/API error payload.
func errorMessage(failed *wire.Error) string {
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

// signIn requests an OAuth2 client-credentials token for the given tenant and scope.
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

// chatsPath returns the path to the persisted conversations map.
func (b *bot) chatsPath() string {
	return filepath.Join(b.link.Folder(), "conversations.json")
}

func (b *bot) Identity() gateway.Person {
	b.mu.Lock()
	defer b.mu.Unlock()
	return gateway.Person{ID: "28:" + b.app, Name: strs.Filled(b.name, "Teams bot"), Bot: true}
}

func (b *bot) Close() error { return nil }

// trusted reports whether address is an approved Microsoft service host or the configured ServiceURL.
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

// admit verifies a Bot Framework or Agent 365 bearer JWT against the expected issuer, audience, and serviceUrl.
func (b *bot) admit(ctx context.Context, token, service string) error {
	if token == "" {
		return errors.New("missing authorization token")
	}
	// Unverified claims are used only to select the matching tenant JWKS endpoint before signature verification.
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
			return errors.New("unauthorized caller application")
		}
		return nil
	}
	claims, err := b.keys.Verify(ctx, token)
	if err != nil {
		return err
	}
	if claims.Text("iss") != frameworkIssuer || !claims.For(audiences...) {
		return errors.New("invalid Bot Framework token")
	}
	if strings.TrimRight(claims.Text("serviceurl"), "/") != strings.TrimRight(service, "/") {
		return errors.New("token serviceUrl mismatch")
	}
	return nil
}

// tenantKeys returns the cached JWKS verifier for tenant, evicting the oldest entry past mostTenants.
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

// activity represents an incoming Bot Framework Activity payload.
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

// Posted handles an incoming Teams webhook activity request.
func (b *bot) Posted(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxPost))
	var a activity
	if err != nil || r.Method != http.MethodPost || json.Unmarshal(body, &a) != nil {
		http.Error(w, "Invalid Teams activity request.", http.StatusBadRequest)
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer"))
	if err := b.admit(r.Context(), token, a.ServiceURL); err != nil {
		b.link.Log().Warn().Err(err).Msg("Rejected unauthenticated Teams webhook request")
		http.Error(w, "Invalid authorization token.", http.StatusUnauthorized)
		return
	}
	if !b.trusted(a.ServiceURL) {
		b.link.Log().Warn().Str("service", a.ServiceURL).Msg("Rejected Teams webhook request with untrusted serviceUrl")
		http.Error(w, "Untrusted serviceUrl.", http.StatusForbidden)
		return
	}
	b.learn(a)
	answer := b.arrived(a)
	// Adaptive Card invoke requests expect a status message payload; other activities only need 200 OK.
	if a.Type != "invoke" || a.Name != "adaptiveCard/action" {
		w.WriteHeader(http.StatusOK)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"statusCode": 200, "type": "application/vnd.microsoft.activity.message", "value": answer})
}

// place extracts the gateway.Chat identifier, kind, and channel thread ID from activity.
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

// learn records conversation metadata and the bot's display name from an incoming activity.
func (b *bot) learn(a activity) {
	if a.Conversation.ID == "" {
		return
	}
	chat := place(a)
	b.mu.Lock()
	// Preserve existing metadata fields when an activity omits them.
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
			b.link.Log().Warn().Err(err).Msg("Failed to save Teams conversation list")
		}
	}
}

// atTag matches Teams <at>...</at> mention tags.
var atTag = regexp.MustCompile(`(?s)<at[^>]*>.*?</at>`)

// pressed decodes button callback data from an Adaptive Card submission.
type pressed struct {
	Data   string `json:"icebath"`
	Action struct {
		Data struct {
			Data string `json:"icebath"`
		} `json:"data"`
	} `json:"action"`
}

// arrived dispatches an incoming activity (message, edit, delete, card action, or file consent) to the host.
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
			return "That option is no longer available."
		}
		b.link.Receive(gateway.Message{ID: strs.Filled(a.ID, strs.Random(12)), Chat: chat, From: from,
			Press: &gateway.Press{Data: data, Message: a.ReplyTo}})
		return "Got it."
	case a.Type == "messageDelete":
		if a.ID != "" {
			b.link.Receive(gateway.Message{ID: a.ID, Chat: chat, From: from, Withdrawn: true})
		}
		return ""
	case a.Type != "message" && a.Type != "messageUpdate":
		return ""
	}
	out := gateway.Message{ID: a.ID, Chat: chat, From: from, Mentioned: chat.Kind == gateway.Direct, Edited: a.Type == "messageUpdate"}
	out.Time, _ = time.Parse(time.RFC3339, a.Timestamp)
	text := a.Text
	for _, entity := range a.Entities {
		if entity.Type != "mention" {
			continue
		}
		if own[entity.Mentioned.ID] {
			out.Mentioned = true
			// Strip mentions of the bot itself from the user prompt.
			text = strings.ReplaceAll(text, entity.Text, "")
		} else if strings.HasPrefix(entity.Mentioned.ID, "28:") {
			out.Others = true
		}
	}
	out.Others = out.Others && !out.Mentioned
	// Replace <at>Name</at> tags for other participants with @Name.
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
			// Skip HTML mirrors and Adaptive Cards, which are not downloadable files.
		default:
			file := gateway.File{Kind: gateway.KindOf(attachment.Name), Name: attachment.Name, MIME: attachment.ContentType, URL: attachment.ContentURL}
			if family, _, _ := strings.Cut(kind, "/"); family == "image" {
				file.Kind = gateway.Image
			}
			// Attachments hosted on trusted Bot Framework URLs require the bot's bearer token.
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

// Fetch downloads a Bot Framework-hosted attachment using the bot's bearer token.
func (b *bot) Fetch(ctx context.Context, file gateway.File) (io.ReadCloser, error) {
	if !b.trusted(file.ID) {
		return nil, errors.New("Untrusted file URL; refusing to send bot token.")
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
		return nil, fmt.Errorf("Teams returned %s when downloading the file.", response.Status)
	}
	return response.Body, nil
}

// Describe returns stored metadata for a conversation ID or AAD user object ID.
func (b *bot) Describe(_ context.Context, id string) (gateway.Chat, error) {
	b.mu.Lock()
	known, ok := b.chats[id]
	b.mu.Unlock()
	if !ok {
		return gateway.Chat{ID: id, Kind: gateway.Direct}, nil
	}
	return gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title, Scope: known.Team}, nil
}

// Chats returns all known Teams conversations.
func (b *bot) Chats(context.Context) ([]gateway.Chat, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]gateway.Chat, 0, len(b.chats))
	for id, known := range b.chats {
		out = append(out, gateway.Chat{ID: id, Kind: known.Kind, Title: known.Title})
	}
	return out, nil
}
