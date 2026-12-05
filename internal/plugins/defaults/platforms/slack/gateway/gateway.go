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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/gateway/markup"
	slackconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/slack/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// messageLimit keeps a message under Slack's documented 40,000 character limit for a message's text, past which Slack truncates it. The
// host splits a longer reply into several messages. blockLimit is Slack's 3,000 character limit for a section block's text, and the text
// over buttons is split into sections within it.
const (
	messageLimit = 39000
	blockLimit   = 3000
)

// How long what Slack tells of a person or a channel is remembered, and how long a call of Slack's API may take, an upload among them
const (
	knownFor  = 30 * time.Minute
	callLimit = 5 * time.Minute
)

// How many chats the workspace they are in is remembered for, and how many threads and people what is kept of each is remembered for
const (
	homesKept  = 8192
	threadKept = 4096
)

// Most buttons one message shows before the choices of a question go in a menu to pick from, and most images one message holds
const (
	mostButtons = 25
	mostFiles   = 10
)

// What the agent is told of how Slack shows its replies, by the layout the profile has them in
var layoutHints = map[string]string{
	slackconfig.LayoutText: "You are on Slack. Standard Markdown is rewritten to Slack's own marks: bold, italic, struck text, code, code " +
		"blocks, links, quotes and lists all show, headings become bold lines, and tables are shown as a plain text block, so prefer lists.",
	slackconfig.LayoutMarkdown: "You are on Slack, which renders standard Markdown in your replies: headings, bold, italic, struck " +
		"text, code, code blocks, links, quotes and lists all show.",
	slackconfig.LayoutBlocks: "You are on Slack, where your replies are laid out in Slack's blocks: headings, bold, italic, struck text, code, " +
		"code blocks, links, quotes, lists and real tables all show, so use a table where it makes an answer clearer.",
}

// What the agent is told of writing on Slack whatever the layout of its replies
const fileHint = " Keep replies conversational. To send a file, put MEDIA:/absolute/path on its own line, and it is uploaded into " +
	"the chat."

func Register(registry *gateway.Registry) {
	registry.Register(gateway.Platform{
		Name:         slackconfig.Name,
		Title:        "Slack",
		About:        "Your app in a Slack workspace",
		Limit:        messageLimit,
		Render:       func(markdown string) string { return markup.Render(markdown, markup.Slack) },
		Buttons:      true,
		MostButtons:  mostButtons,
		LongestLabel: optionLimit,
		Lists:        true,
		MostFiles:    mostFiles,
		Hint:         layoutHints[slackconfig.LayoutText] + fileHint,
		HintOf: func(cfg *config.Config) string {
			if hint, ok := layoutHints[cfg.GetString(slackconfig.Layout)]; ok {
				return hint + fileHint
			}
			return layoutHints[slackconfig.LayoutText] + fileHint
		},
		Access:        slackconfig.Shape,
		SharedThreads: true,
		Ready: func(cfg *config.Config) bool {
			return len(tokens(cfg.GetString(slackconfig.BotToken))) > 0 && strings.TrimSpace(cfg.GetString(slackconfig.AppToken)) != ""
		},
		Connect: connect,
	})
}

// The bot tokens a setting holds, one for each workspace the app is installed in, each once
func tokens(setting string) []string {
	var out []string
	for _, token := range strings.FieldsFunc(setting, func(r rune) bool { return r == ',' || unicode.IsSpace(r) }) {
		if !slices.Contains(out, token) {
			out = append(out, token)
		}
	}
	return out
}

// A workspace the app is installed in: the client of the bot token it has there, that token, who the app's bot user is there, and the
// workspace's id
type workspace struct {
	api   *slack.Client
	token string
	// Who the app's bot user is there by id and by name, the bot of the app there, and the workspace's id
	user, name, bot, team string
}

// Whether a message of the user or of the bot was written by the app in the workspace
func (w workspace) wrote(user, bot string) bool {
	return user != "" && user == w.user || bot != "" && bot == w.bot
}

// A profile's app in the Slack workspaces it is installed in, which one socket of the app carries the events of. The first workspace of
// its tokens is the one it is known by
type app struct {
	link   *gateway.Link
	api    *slack.Client
	socket *socketmode.Client
	token  string
	// Who the app's bot user is in the first workspace, and that workspace
	user, bot, team, name string
	// The app itself, which is the same in every workspace, empty where Slack would not tell it
	id string

	mu sync.Mutex
	// The other workspaces the app is installed in, by id
	others map[string]workspace
	// The workspace each chat the app heard of is in, by chat
	homes bounded[string]
	// People and channels Slack was asked about, each with when, by workspace and id
	people   map[string]known[gateway.Person]
	channels map[string]known[gateway.Chat]
	// Addresses the answers of pressed buttons are posted to, by the token the host answers them with
	answers map[string]string
	// Slash commands whose answers go to the one who typed them alone, by the id they came with (receive.go)
	privates map[string]*private
	// Commands the profile's chats run, by name and alias, nil until the host told them (receive.go)
	commands map[string]bool
	// Threads the app was called in since it connected, by workspace, chat and thread (receive.go)
	called bounded[bool]
	// The channel each person looks at beside a talk with the app, by workspace and person (receive.go)
	viewing bounded[string]
	// Who wrote in each thread last, whom a reply streamed there is for, by chat and thread (stream.go)
	askers bounded[string]
	// Replies being written that show in their chat, by chat and thread (stream.go)
	flows map[string]*flow
	// Names of the threads the app hung under a first message of its own, and the threads of direct chats named already, by chat and
	// thread (send.go)
	seeds  bounded[string]
	titled bounded[bool]
	// Messages that show to one person alone, which Slack changes and takes back at the address their press came with, by id (receive.go)
	ephemerals bounded[string]
	// Messages that show the tasks of a reply under way, by chat and thread (tasks.go)
	cards bounded[string]
	// When the app first said it works on a reply under each thread and what the host has it say it does, by chat and thread (send.go)
	working map[string]labour
	stop    context.CancelFunc
	done    chan struct{}
	// The socket was open once, after which a failure for good ends the connection
	open atomic.Bool
	// statusless is set when Slack does not show a thread status for the app, because the app is not a Slack agent.
	statusless atomic.Bool
	// unstreamed is set when Slack refuses to stream the app's replies.
	unstreamed atomic.Bool
}

type known[T any] struct {
	value T
	at    time.Time
}

// Values by key, the one kept longest given up once more than a number of them are kept
type bounded[V any] struct {
	values map[string]V
	order  []string
}

// Keeps the value, the oldest key given up past most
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

// The value kept for the key, false for none
func (b *bounded[V]) get(key string) (V, bool) {
	value, ok := b.values[key]
	return value, ok
}

// Lets go of the value kept for the key
func (b *bounded[V]) forget(key string) {
	if _, ok := b.values[key]; !ok {
		return
	}
	delete(b.values, key)
	b.order = slices.DeleteFunc(b.order, func(kept string) bool { return kept == key })
}

// Signs the app in to each workspace its bot tokens are of and opens its socket, which Slack's library keeps open and opens again when it
// falls. A call of Slack's API is given up past a while, so one that stalls holds up nothing for long, and one Slack turns away for being
// busy is tried again when Slack says
func connect(ctx context.Context, link *gateway.Link) (gateway.Connection, error) {
	bots := tokens(link.Config.GetString(slackconfig.BotToken))
	if len(bots) == 0 {
		return nil, errors.New("Slack has no bot token. Copy your app's bot token into /settings slack.")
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
			return nil, fmt.Errorf("The bot token number %d of Slack was refused. %w", i+1, explained(err))
		}
		switch {
		case i == 0:
			a.api, a.token, a.user, a.bot, a.team, a.name = w.api, w.token, w.user, w.bot, w.team, w.name
		case w.team == a.team:
			link.Log().Warn().Str("workspace", w.team).
				Msg("Two Slack bot tokens belong to the same workspace, so the first token is used there")
		default:
			if a.others == nil {
				a.others = map[string]workspace{}
			}
			if _, twice := a.others[w.team]; !twice {
				a.others[w.team] = w
			}
		}
	}
	// The app is the same in every workspace it is installed in, and its one socket takes the events of all of them, so no two profiles
	// connect it at once
	if a.bot != "" {
		if found, err := a.api.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: a.bot, TeamID: a.team}); err == nil {
			a.id = found.AppID
		} else {
			link.Log().Debug().Err(err).Msg("Slack did not return the bot's app")
		}
	}
	env := link.Env()
	a.socket = socketmode.New(a.api, socketmode.OptionDialer(&websocket.Dialer{Proxy: httpx.Proxy(env), HandshakeTimeout: 30 * time.Second,
		NetDialContext: httpx.Dial, TLSClientConfig: &tls.Config{RootCAs: httpx.Pool(env), MinVersion: tls.VersionTLS12}}))
	running, stop := context.WithCancel(link.Context())
	a.stop = stop
	// The first thing the socket tells is whether Slack let the app in. What fails for good after that ends the connection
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

// Signs a bot token in: the workspace it is of and who the app's bot user is there. What keeps the app from reading everything there is
// logged for the user to mend
func (a *app) signIn(ctx context.Context, token, appToken string) (workspace, error) {
	api := slack.New(token, slack.OptionAppLevelToken(appToken), slack.OptionHTTPClient(a.link.Client(callLimit)),
		slack.OptionRetryConfig(retrying()))
	who, err := api.AuthTestContext(ctx)
	if err != nil {
		return workspace{}, err
	}
	place := strs.Filled(who.Team, who.TeamID)
	// A token of a person in place of the bot's acts as that person, which the app's settings are not meant for
	if who.BotID == "" {
		a.link.Log().Warn().Str("workspace", place).Str("user", who.User).Msg("A Slack bot token is a user token, so the app acts as that " +
			"user. Copy your app's Bot User OAuth Token, which starts with xoxb, into /settings slack")
	}
	// An app that reads direct chats but not those of several people misses what is written to it in the latter
	granted := map[string]bool{}
	for _, scope := range strings.Split(who.Header.Get("X-OAuth-Scopes"), ",") {
		granted[strings.TrimSpace(scope)] = true
	}
	if granted["im:history"] && !granted["mpim:history"] {
		a.link.Log().Warn().Str("workspace", place).Msg("The app can't read group direct chats in a Slack workspace because it " +
			"lacks the mpim:history scope. Add mpim:history and mpim:read to its bot scopes and message.mpim to its events, then install " +
			"the app to the workspace again")
	}
	return workspace{api: api, token: token, user: who.UserID, name: who.User, bot: who.BotID, team: who.TeamID}, nil
}

// Says that the socket failed for good: to connect while it opens, and as a connection lost once it was open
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

// How a call of Slack's API is tried again: after a connection that broke, after Slack asked to be left alone for a while, which it
// says how long, and after a failure of Slack's own servers, a few times each
func retrying() slack.RetryConfig {
	cfg := slack.DefaultRetryConfig()
	cfg.Handlers = append(slack.AllBuiltinRetryHandlers(cfg), slack.NewServerErrorRetryHandler(cfg))
	return cfg
}

// Why Slack would not let the app in, in words that say what to do. Slack asking the app to wait is a failure no try mends before then
func explained(err error) error {
	if limited, ok := errors.AsType[*slack.RateLimitedError](err); ok {
		return &gateway.Later{Err: fmt.Errorf("Slack asked the app to wait %s before it calls again, so it connects again then.",
			strs.Span(limited.RetryAfter)), Until: time.Now().Add(limited.RetryAfter)}
	}
	switch said := err.Error(); {
	case strings.Contains(said, "invalid_auth"), strings.Contains(said, "not_authed"), strings.Contains(said, "token_revoked"),
		strings.Contains(said, "account_inactive"):
		return errors.New("Slack does not know the app's tokens. Copy the bot token and the app token again into /settings slack.")
	case strings.Contains(said, "not_allowed_token_type"):
		return errors.New("The Slack app token is not an app-level token. Create an app-level token that starts with xapp and has the " +
			"connections write scope, then put it into App token in /settings slack.")
	case strings.Contains(said, "missing_scope"):
		return fmt.Errorf("Slack says the app lacks a scope: %s. Add it on your app's OAuth and Permissions page and install the "+
			"app again.", said)
	case strings.Contains(said, "socket_mode") || strings.Contains(said, "app_not_socket_mode"):
		return errors.New("Socket Mode is off for the app. Turn it on in your app's settings at api.slack.com/apps.")
	}
	return fmt.Errorf("Slack could not be reached: %w", err)
}

// Whether a failure to open the socket is one no later try mends, as a token or a scope Slack refuses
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

// Reads what the socket tells until the connection ends: events of the workspaces, pressed buttons and slash commands, each told to
// Slack as taken at once, since Slack sends again whatever is not taken within three seconds, and then made something of beside the rest,
// so one that waits on Slack holds up no other. A slash command is told at once that it runs, which only the one who typed it sees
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
					Msg("The Slack socket could not be opened")
			case socketmode.EventTypeErrorBadMessage:
				// What Slack's library can't read, such as an event of a kind it does not know, is still taken and read here
				if bad, ok := event.Data.(*socketmode.ErrorBadMessage); ok {
					a.unread(ctx, bad.Message)
				}
			case socketmode.EventTypeEventsAPI, socketmode.EventTypeInteractive:
				a.socket.Ack(*event.Request)
				go a.handle(event.Request.Type, event.Request.Payload)
			case socketmode.EventTypeSlashCommand:
				if ran := running(event.Request.Payload); ran != nil {
					a.socket.Ack(*event.Request, ran)
				} else {
					a.socket.Ack(*event.Request)
				}
				go a.handle(event.Request.Type, event.Request.Payload)
			}
		}
	}
}

// Makes something of one envelope by its kind
func (a *app) handle(kind string, payload json.RawMessage) {
	switch kind {
	case "events_api":
		a.event(payload)
	case "interactive":
		a.pressed(payload)
	case "slash_commands":
		a.slashed(payload)
	}
}

// Takes an envelope Slack's library could not read, then makes what it can of it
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
	if envelope.Type == "slash_commands" {
		if ran := running(envelope.Payload); ran != nil {
			answer = ran
		}
	}
	if err := a.socket.AckCtx(ctx, envelope.ID, answer); err != nil {
		a.link.Log().Debug().Err(err).Msg("A Slack envelope could not be handled")
	}
	go a.handle(envelope.Type, envelope.Payload)
}

// Who the app is, by the id of the app where Slack told it, which is the same in every workspace it is installed in, and by the name of
// its bot user
func (a *app) Identity() gateway.Person {
	return gateway.Person{ID: strs.Filled(a.id, a.user), Name: a.name, Bot: true}
}

// Ends what shows replies being written, then the socket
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

// The workspace of the id, the first one for none or for one the app is not known in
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

// Every workspace the app is installed in, the first one first
func (a *app) workspaces() []workspace {
	out := []workspace{a.in("")}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, other := range a.others {
		out = append(out, other)
	}
	return out
}

// Whether the message of the user or of the bot was written by the app in any workspace it is installed in
func (a *app) ours(user, bot string) bool {
	return slices.ContainsFunc(a.workspaces(), func(w workspace) bool { return w.wrote(user, bot) })
}

// The workspace of the chat: the one the chat names, otherwise the one it was heard of in, otherwise the first
func (a *app) at(place gateway.Chat) workspace {
	team := place.Scope
	if team == "" {
		a.mu.Lock()
		team, _ = a.homes.get(place.ID)
		a.mu.Unlock()
	}
	return a.in(team)
}

// Keeps the workspace a chat is in, so what is posted there later goes through the token the app has in that workspace
func (a *app) learn(chat, team string) {
	if chat == "" || team == "" {
		return
	}
	a.mu.Lock()
	a.homes.put(chat, team, homesKept)
	a.mu.Unlock()
}

// Runs a call of Slack's API through the workspace of the chat. A chat the app heard of in no workspace yet, while it is installed in
// several, is looked for in each of them in turn, the first that knows it kept as its own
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

// Whether Slack refused a call because the chat is not one of the workspace of the token, which another workspace of the app may know
func elsewhere(err error) bool {
	refused, ok := errors.AsType[slack.SlackErrorResponse](err)
	return ok && (refused.Err == "channel_not_found" || refused.Err == "not_in_channel" || refused.Err == "user_not_found")
}
