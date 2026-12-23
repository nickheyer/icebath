package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/gorilla/websocket"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/socketmode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/gateway/markup"
	slackconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// messageLimit stays below Slack's 40,000-character message limit before truncation; longer replies are split across messages.
// blockLimit matches Slack's 3,000-character limit for section block text.
const (
	messageLimit = 39000
	blockLimit   = 3000
)

// knownFor caches user and channel lookups; callLimit bounds individual Slack API requests including uploads.
const (
	knownFor  = 30 * time.Minute
	callLimit = 5 * time.Minute
)

// Cache capacities for chat workspace mappings and per-thread/user state.
const (
	homesKept  = 8192
	threadKept = 4096
)

// Slack limits interactive action buttons and file attachments per message.
const (
	mostButtons = 25
	mostFiles   = 10
)

// The Slack formatting behavior described to the agent for each layout mode.
const (
	textHint = "You are on Slack. Standard Markdown is converted to Slack mrkdwn: bold, italic, strikethrough, inline code, code " +
		"blocks, links, blockquotes, and lists are supported. Headings render as bold lines and tables render as code blocks, so prefer lists."
	markdownHint = "You are on Slack, which renders standard Markdown in your replies: headings, bold, italic, strikethrough, " +
		"inline code, code blocks, links, blockquotes, and lists are supported."
	blocksHint = "You are on Slack, where replies use Slack blocks: headings, bold, italic, strikethrough, inline code, " +
		"code blocks, links, blockquotes, lists, and native tables are all supported, so use tables when they improve clarity."
)

// layoutHint returns the formatting hint for a configured layout mode, and the text layout's hint for an unknown mode.
func layoutHint(layout string) string {
	switch layout {
	case slackconfig.LayoutMarkdown:
		return markdownHint
	case slackconfig.LayoutBlocks:
		return blocksHint
	}
	return textHint
}

// fileHint instructs the agent on reply tone and local file attachments on Slack.
const fileHint = " Keep replies conversational. To send a file, put MEDIA:/absolute/path on its own line so it is uploaded to the chat."

// Register registers the Slack chat app. offered tells the agent's hint whether Slack tools are offered on Slack (notes.go).
func Register(registry *gateway.Registry, offered *tools.Registry) {
	registry.Register(gateway.Platform{
		Name:            slackconfig.Name,
		Title:           "Slack",
		About:           "Your app in a Slack workspace",
		Limit:           messageLimit,
		Render:          func(markdown string) string { return markup.Render(markdown, markup.Slack) },
		Buttons:         true,
		MostButtons:     mostButtons,
		LongestLabel:    optionLimit,
		Lists:           true,
		MostFiles:       mostFiles,
		Hint:            textHint + fileHint + apilessNote,
		HintOf:          func(cfg *config.Config) string { return hinted(cfg, offered) },
		Address:         targeted,
		Access:          slackconfig.Shape,
		SharedThreads:   true,
		ThreadedReplies: true,
		Ready: func(cfg *config.Config) bool {
			return len(tokens(cfg.GetString(slackconfig.BotToken))) > 0 && strings.TrimSpace(cfg.GetString(slackconfig.AppToken)) != ""
		},
		Connect: connect,
	})
}

// tokens extracts deduplicated bot tokens from a comma- or whitespace-separated config string.
func tokens(setting string) []string {
	var out []string
	for _, token := range strings.FieldsFunc(setting, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if !slices.Contains(out, token) {
			out = append(out, token)
		}
	}
	return out
}

// workspace holds the Slack API client, token, bot identity, and team ID for one installed workspace.
type workspace struct {
	api   *slack.Client
	token string
	// Bot user ID, username, bot ID, and workspace team ID.
	user, name, bot, team string
}

// wrote reports whether a message was posted by this bot user or bot ID in the workspace.
func (w workspace) wrote(user, bot string) bool {
	return user != "" && user == w.user || bot != "" && bot == w.bot
}

// app manages a Slack Socket Mode connection and its workspaces for one profile. The first token defines the primary workspace.
type app struct {
	link   *gateway.Link
	api    *slack.Client
	socket *socketmode.Client
	token  string
	// Primary workspace bot user ID, bot ID, team ID, and display name.
	user, bot, team, name string
	// Shared Slack app ID across workspaces, empty if unavailable.
	id string

	mu sync.Mutex
	// Additional installed workspaces keyed by team ID.
	others map[string]workspace
	// Workspace team ID keyed by chat ID.
	homes bounded[string]
	// Cached user and channel lookups keyed by workspace and ID.
	people   map[string]known[gateway.Person]
	channels map[string]known[gateway.Chat]
	// Button response_url callbacks keyed by callback token.
	answers map[string]string
	// Slash command metadata keyed by synthetic message ID (receive.go).
	privates map[string]*private
	// Per-session order of slash commands on their way to the gateway (lanes.go).
	turns lanes
	// The gateway's command menu as Slack reaches it, nil until the host provides it (receive.go). Read without mu.
	menu atomic.Pointer[commandMenu]
	// Threads where the bot was mentioned since connect, keyed by workspace, channel, and thread (receive.go).
	called bounded[bool]
	// Currently viewed channel keyed by workspace and user ID (receive.go).
	viewing bounded[string]
	// Most recent user ID per thread, used as stream recipient metadata (stream.go).
	askers bounded[string]
	// Active draft or streamed reply states keyed by chat and thread (stream.go).
	flows map[string]*flow
	// Thread root titles and already-titled DM threads keyed by chat and thread (send.go).
	seeds  bounded[string]
	titled bounded[bool]
	// Ephemeral response_url targets keyed by synthetic message ID (receive.go).
	ephemerals bounded[string]
	// Active task card message timestamps keyed by chat and thread (tasks.go).
	cards bounded[string]
	// User IDs keyed by workspace and lowercase @handle (targets.go).
	handles bounded[string]
	// Home workspace IDs of people keyed by workspace and user ID, from users.info.
	teams bounded[string]
	// Stored direct message thread marks keyed by workspace, channel and thread (nil until read), and the threads caught up on this
	// connection (missed.go).
	marks  map[string]string
	caught bounded[bool]
	// One-time code cards waiting for their author, keyed by button token (vault.go).
	codes bounded[*codeCard]
	// Whether delivered messages need a reply, keyed by chat and message timestamp; unknown ones are absent (expect.go).
	expects bounded[bool]
	// Active assistant status state per chat and thread (send.go).
	working map[string]labour
	stop    context.CancelFunc
	done    chan struct{}
	// open records whether Socket Mode has connected at least once.
	open atomic.Bool
	// statusless records that Slack rejected assistant thread status updates for this app.
	statusless atomic.Bool
	// unstreamed records that Slack rejected reply streaming for this app.
	unstreamed atomic.Bool
}

type known[T any] struct {
	value T
	at    time.Time
}

// bounded stores key-value entries with FIFO eviction once capacity exceeds most.
type bounded[V any] struct {
	values map[string]V
	order  []string
}

// put inserts or updates key and evicts the oldest entry if the map exceeds most.
func (b *bounded[V]) put(key string, value V, most int) {
	if b.values == nil {
		b.values = map[string]V{}
	}
	if _, ok := b.values[key]; !ok {
		b.order = append(b.order, key)
	}
	b.values[key] = value
	for len(b.order) > most {
		delete(b.values, b.order[0])
		b.order = b.order[1:]
	}
}

// get returns the value stored for key, or false if absent.
func (b *bounded[V]) get(key string) (V, bool) {
	value, ok := b.values[key]
	return value, ok
}

// forget deletes key from the bounded map.
func (b *bounded[V]) forget(key string) {
	if _, ok := b.values[key]; !ok {
		return
	}
	delete(b.values, key)
	b.order = slices.DeleteFunc(b.order, func(kept string) bool { return kept == key })
}

// connect authenticates every configured bot token and starts the Socket Mode client.
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	bots := tokens(link.Config.GetString(slackconfig.BotToken))
	if len(bots) == 0 {
		return nil, errors.New("Missing Slack bot token. Copy your app's bot token into /settings slack.")
	}
	appToken := strings.TrimSpace(link.Config.GetString(slackconfig.AppToken))
	a := &app{link: link, people: map[string]known[gateway.Person]{}, channels: map[string]known[gateway.Chat]{}, answers: map[string]string{},
		done: make(chan struct{})}
	for i, token := range bots {
		w, err := a.signIn(ctx, token, appToken)
		if err != nil {
			if _, later := errors.AsType[*slack.RateLimitedError](err); later || len(bots) == 1 {
				return nil, explained(err)
			}
			return nil, fmt.Errorf("Slack rejected bot token #%d: %w", i+1, explained(err))
		}
		switch {
		case i == 0:
			a.api, a.token, a.user, a.bot, a.team, a.name = w.api, w.token, w.user, w.bot, w.team, w.name
		case w.team == a.team:
			link.Log().Warn().Str("workspace", w.team).
				Msg("Duplicate Slack bot tokens for the same workspace; using the first token")
		default:
			if a.others == nil {
				a.others = map[string]workspace{}
			}
			if _, twice := a.others[w.team]; !twice {
				a.others[w.team] = w
			}
		}
	}
	// Resolve the shared Slack app ID; Socket Mode delivers events for all workspaces on one socket.
	if a.bot != "" {
		if found, err := a.api.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: a.bot, TeamID: a.team}); err == nil {
			a.id = found.AppID
		} else {
			link.Log().Debug().Err(err).Msg("Slack did not return bot app metadata")
		}
	}
	env := link.Env()
	a.socket = socketmode.New(a.api, socketmode.OptionDialer(&websocket.Dialer{Proxy: httpx.Proxy(env), HandshakeTimeout: 30 * time.Second,
		NetDialContext: httpx.Dial, TLSClientConfig: &tls.Config{RootCAs: httpx.Pool(env), MinVersion: tls.VersionTLS12}}))
	running, stop := context.WithCancel(link.Context())
	a.stop = stop
	// Report initial connection success or permanent failure through opened.
	opened := make(chan error, 1)
	go a.listen(running, opened)
	go func() {
		defer close(a.done)
		if err := a.socket.RunContext(running); err != nil && running.Err() == nil {
			a.failed(opened, err)
		}
	}()
	select {
	case err := <-opened:
		if err != nil {
			stop()
			return nil, explained(err)
		}
		return a, nil
	case <-ctx.Done():
		stop()
		return nil, ctx.Err()
	}
}

// signIn verifies a Slack bot token via auth.test and logs warnings for misconfigured token types or scopes.
func (a *app) signIn(ctx context.Context, token, appToken string) (workspace, error) {
	api := slack.New(token, slack.OptionAppLevelToken(appToken), slack.OptionHTTPClient(a.link.Client(callLimit)),
		slack.OptionRetryConfig(retrying()))
	who, err := api.AuthTestContext(ctx)
	if err != nil {
		return workspace{}, err
	}
	place := strs.Filled(who.Team, who.TeamID)
	// Warn if a user OAuth token was supplied instead of a bot token.
	if who.BotID == "" {
		a.link.Log().Warn().Str("workspace", place).Str("user", who.User).Msg("Configured Slack token is a user token instead of a bot token. " +
			"Copy your app's Bot User OAuth Token (xoxb-...) into /settings slack")
	}
	// Warn when DM history is granted without group DM (mpim) scopes.
	granted := map[string]bool{}
	for _, scope := range strings.Split(who.Header.Get("X-OAuth-Scopes"), ",") {
		granted[strings.TrimSpace(scope)] = true
	}
	if granted["im:history"] && !granted["mpim:history"] {
		a.link.Log().Warn().Str("workspace", place).Msg("Slack app lacks mpim:history scope and cannot read group DMs. " +
			"Add mpim:history and mpim:read bot scopes plus the message.mpim event, then reinstall the app")
	}
	return workspace{api: api, token: token, user: who.UserID, name: who.User, bot: who.BotID, team: who.TeamID}, nil
}

// failed reports a fatal socket error either during initial connection or after the socket opened.
func (a *app) failed(opened chan<- error, err error) {
	if a.open.Load() {
		a.link.Lost(explained(err))
		return
	}
	select {
	case opened <- err:
	default:
	}
}

// retrying builds the Slack API retry policy covering connection resets, rate limits, and 5xx responses.
func retrying() slack.RetryConfig {
	cfg := slack.DefaultRetryConfig()
	cfg.Handlers = append(slack.AllBuiltinRetryHandlers(cfg), slack.NewServerErrorRetryHandler(cfg))
	return cfg
}

// explained translates Slack API errors into actionable user-facing errors.
func explained(err error) error {
	if limited, ok := errors.AsType[*slack.RateLimitedError](err); ok {
		return &gateway.Later{Err: fmt.Errorf("Slack rate limited the app; retry in %s.",
			strs.Span(limited.RetryAfter)), Until: time.Now().Add(limited.RetryAfter)}
	}
	switch said := err.Error(); {
	case strings.Contains(said, "invalid_auth"), strings.Contains(said, "not_authed"), strings.Contains(said, "token_revoked"),
		strings.Contains(said, "account_inactive"):
		return errors.New("Slack rejected the app tokens. Re-enter the bot token and app token in /settings slack.")
	case strings.Contains(said, "not_allowed_token_type"):
		return errors.New("Invalid Slack app token type. Create an app-level token (xapp-...) with the connections:write scope and set App token in /settings slack.")
	case strings.Contains(said, "missing_scope"):
		return fmt.Errorf("Slack app is missing a required scope: %s. Add it under OAuth & Permissions and reinstall the app.", said)
	case strings.Contains(said, "socket_mode") || strings.Contains(said, "app_not_socket_mode"):
		return errors.New("Socket Mode is disabled for this app. Enable it in your app settings at api.slack.com/apps.")
	}
	return fmt.Errorf("Slack connection failed: %w", err)
}

// lasting reports whether a socket error is permanent (bad credentials, missing scopes, or disabled Socket Mode).
func lasting(err error) bool {
	said := err.Error()
	for _, word := range []string{"invalid_auth", "not_authed", "token_revoked", "account_inactive", "not_allowed_token_type", "missing_scope",
		"app_not_socket_mode"} {
		if strings.Contains(said, word) {
			return true
		}
	}
	return false
}

// listen reads Socket Mode events, acknowledges each within Slack's 3-second window, and dispatches handlers concurrently.
func (a *app) listen(ctx context.Context, opened chan<- error) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-a.socket.Events:
			if !ok {
				return
			}
			switch event.Type {
			case socketmode.EventTypeConnected:
				if !a.open.Swap(true) {
					select {
					case opened <- nil:
					default:
					}
				}
			case socketmode.EventTypeInvalidAuth:
				a.failed(opened, errors.New("invalid_auth"))
				if a.open.Load() {
					return
				}
			case socketmode.EventTypeConnectionError:
				failure, _ := event.Data.(*slack.ConnectionErrorEvent)
				if failure == nil || failure.ErrorObj == nil {
					continue
				}
				if lasting(failure.ErrorObj) {
					a.failed(opened, failure.ErrorObj)
					continue
				}
				a.link.Log().Warn().Err(failure.ErrorObj).Str("again", strs.Span(failure.Backoff)).
					Msg("Slack socket connection failed")
			case socketmode.EventTypeErrorBadMessage:
				// Parse event types that slack-go does not recognize natively.
				if bad, ok := event.Data.(*socketmode.ErrorBadMessage); ok {
					a.unread(ctx, bad.Message)
				}
			case socketmode.EventTypeEventsAPI, socketmode.EventTypeInteractive:
				// A one-time code modal answers through the ack itself, so it is handled before acknowledging.
				if reply, ok := a.codeSubmitted(event.Request.Payload); ok {
					if reply != nil {
						a.socket.Ack(*event.Request, reply)
					} else {
						a.socket.Ack(*event.Request)
					}
					continue
				}
				a.socket.Ack(*event.Request)
				go a.handle(event.Request.Type, event.Request.Payload)
			case socketmode.EventTypeSlashCommand:
				if ran := a.running(event.Request.Payload); ran != nil {
					a.socket.Ack(*event.Request, ran)
				} else {
					a.socket.Ack(*event.Request)
				}
				a.queue(event.Request.Type, event.Request.Payload)
			}
		}
	}
}

// handle routes one Socket Mode event or interaction payload by envelope type.
func (a *app) handle(kind string, payload json.RawMessage) {
	switch kind {
	case "events_api":
		a.event(payload)
	case "interactive":
		a.pressed(payload)
	}
}

// queue hands one Socket Mode payload over on its own goroutine. A slash command first takes its session's next slot here, where
// commands arrive in the order Slack sent them.
func (a *app) queue(kind string, payload json.RawMessage) {
	if kind == "slash_commands" {
		held := a.turns.take(a.lane(payload))
		go a.slashed(payload, held)
		return
	}
	go a.handle(kind, payload)
}

// unread acknowledges and dispatches raw Socket Mode envelopes that slack-go failed to decode.
func (a *app) unread(ctx context.Context, raw json.RawMessage) {
	var envelope struct {
		ID      string          `json:"envelope_id"`
		Type    string          `json:"type"`
		Payload json.RawMessage `json:"payload"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.ID == "" {
		return
	}
	var answer any
	coded := false
	switch envelope.Type {
	case "slash_commands":
		if ran := a.running(envelope.Payload); ran != nil {
			answer = ran
		}
	case socketmode.RequestTypeInteractive:
		// A one-time code modal answers through the ack itself and is not handled further.
		var reply *modalRefusal
		if reply, coded = a.codeSubmitted(envelope.Payload); reply != nil {
			answer = reply
		}
	}
	if err := a.socket.AckCtx(ctx, envelope.ID, answer); err != nil {
		a.link.Log().Debug().Err(err).Msg("Failed to acknowledge Slack envelope")
	}
	if !coded {
		a.queue(envelope.Type, envelope.Payload)
	}
}

// Identity returns the app identity shared across workspaces.
func (a *app) Identity() gateway.Person {
	return gateway.Person{ID: strs.Filled(a.id, a.user), Name: a.name, Bot: true}
}

// Close finalizes active draft streams and shuts down the Socket Mode connection.
func (a *app) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a.seal(ctx)
	a.stop()
	select {
	case <-a.done:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// in returns the workspace for team, defaulting to the primary workspace.
func (a *app) in(team string) workspace {
	if team != "" && team != a.team {
		a.mu.Lock()
		other, ok := a.others[team]
		a.mu.Unlock()
		if ok {
			return other
		}
	}
	return workspace{api: a.api, token: a.token, user: a.user, name: a.name, bot: a.bot, team: a.team}
}

// workspaces returns all installed workspaces with the primary workspace first.
func (a *app) workspaces() []workspace {
	out := []workspace{a.in("")}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, other := range a.others {
		out = append(out, other)
	}
	return out
}

// ours reports whether user or bot belongs to this app in any installed workspace.
func (a *app) ours(user, bot string) bool {
	return slices.ContainsFunc(a.workspaces(), func(w workspace) bool { return w.wrote(user, bot) })
}

// foreign reports whether m's author belongs to a team outside every installed workspace. A member of a sibling install, such as
// another workspace of the same Enterprise Grid organization, is not foreign.
func (a *app) foreign(m posted, team string) bool {
	author := ""
	for _, value := range []string{m.UserTeam, m.Team} {
		if strings.HasPrefix(value, "T") {
			author = value
			break
		}
	}
	if author == "" || team == "" || author == team {
		return false
	}
	return !slices.ContainsFunc(a.workspaces(), func(w workspace) bool { return w.team == author })
}

// foreignUser reports whether user's home workspace, as users.info reports it, is a T workspace outside every installed one. An
// unknown home workspace is not foreign, the same documented gap as messages that carry no T author team.
func (a *app) foreignUser(w workspace, user string) bool {
	team := a.teamOf(w, user)
	return strings.HasPrefix(team, "T") && team != w.team && !slices.ContainsFunc(a.workspaces(), func(other workspace) bool {
		return other.team == team
	})
}

// teamOf returns user's home workspace ID from the cache the person lookup fills, asking users.info on a miss.
func (a *app) teamOf(w workspace, user string) string {
	key := w.team + "\x00" + user
	a.mu.Lock()
	team, ok := a.teams.get(key)
	a.mu.Unlock()
	if ok {
		return team
	}
	ctx, cancel := context.WithTimeout(a.link.Context(), 15*time.Second)
	defer cancel()
	info, err := w.api.GetUserInfoContext(ctx, user)
	if err != nil {
		return ""
	}
	a.mu.Lock()
	a.teams.put(key, info.TeamID, homesKept)
	a.mu.Unlock()
	return info.TeamID
}

// own returns every bot user ID this app posts as. Each installed workspace has its own bot user, and a permalink to the bot's message
// in one workspace can be pasted into another.
func (a *app) own() []string {
	var out []string
	for _, w := range a.workspaces() {
		if w.user != "" && !slices.Contains(out, w.user) {
			out = append(out, w.user)
		}
	}
	return out
}

// at returns the workspace associated with place, falling back to the primary workspace.
func (a *app) at(place gateway.Chat) workspace {
	team := place.Scope
	if team == "" {
		a.mu.Lock()
		team, _ = a.homes.get(place.ID)
		a.mu.Unlock()
	}
	return a.in(team)
}

// learn caches the workspace team ID associated with chat.
func (a *app) learn(chat, team string) {
	if chat == "" || team == "" {
		return
	}
	a.mu.Lock()
	a.homes.put(chat, team, homesKept)
	a.mu.Unlock()
}

// through invokes call using the chat's workspace, probing other workspaces when an unmapped chat returns a missing-channel error.
func (a *app) through(place gateway.Chat, call func(w workspace) error) error {
	w := a.at(place)
	err := call(w)
	a.mu.Lock()
	_, heard := a.homes.get(place.ID)
	several := len(a.others) > 0
	a.mu.Unlock()
	if err == nil {
		a.learn(place.ID, w.team)
		return nil
	}
	if place.Scope != "" || heard || !several || !elsewhere(err) {
		return err
	}
	for _, other := range a.workspaces() {
		if other.team == w.team {
			continue
		}
		if err = call(other); err == nil {
			a.learn(place.ID, other.team)
			return nil
		}
		if !elsewhere(err) {
			return err
		}
	}
	return err
}

// elsewhere reports whether err indicates the target chat or user is unknown to the current workspace token.
func elsewhere(err error) bool {
	refused, ok := errors.AsType[slack.SlackErrorResponse](err)
	return ok && (refused.Err == "channel_not_found" || refused.Err == "not_in_channel" || refused.Err == "user_not_found")
}
