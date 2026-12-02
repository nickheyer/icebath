// Package access decides who may write to the chat apps of a profile: the people its settings list, the people it approved, the pairing
// codes strangers are given and a person approves, the chats and topics answered in, when a message must name the bot, which bots are
// answered, who may run which commands and the guard against bots that keep answering each other. The host of the chat apps asks it once
// for every message that arrives
package access

import (
	"cmp"
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kinds of chat, by the names sessions record them under
const (
	// One person and the bot
	Direct = "dm"
	// Several people who all write
	Group = "group"
	// A place of a server or a workspace that people post in, such as a Slack channel
	Channel = "channel"
)

// Origins of the sessions a person works in at this computer: the app, icebath chat at a terminal with one question or many, and a code
// editor of theirs. A session of a subagent, of a schedule, of a chat app or of a program that names an origin of its own is none of them
var local = []string{"", "tui", "cli", "oneshot", "local", "desktop", "acp"}

// Whether a session of the origin is one a person works in at this computer, so a command typed in it is theirs rather than a chat app's
func Local(source string) bool {
	return slices.Contains(local, strings.ToLower(strings.TrimSpace(source)))
}

// Who a message is from and where, as its chat app told it
type Request struct {
	// Name of the app, such as telegram
	Platform string
	// Id of the chat on the app
	Chat string
	// Direct, Group or Channel
	Kind string
	// Id of the thread or topic inside the chat, empty for none
	Thread string
	// Id of the sender on the app
	User string
	// Other things the app itself knows the sender by: a handle, a phone number, an email address
	Aliases []string
	// What the sender is called
	Name string
	// The sender is a bot
	Bot bool
	// The message names the bot or answers one of its messages
	Mentioned bool
	// Roles the sender holds in the chat's server, on apps that have them
	Roles []string
	// Other things the chat is known by there: its name, the id of the chat it is a thread of
	ChatAliases []string
	// Text of the message, which the words that count as naming the bot and the command it starts with are looked for in
	Text string
	// The app says the bot already takes part in the thread
	Joined bool
	// The message names other bots and not this one
	Others bool
	// The app itself lets in only who may write there, as its Shape says: the sender counts as let in
	Trusted bool

	// The message is only weighed, with nothing kept, counted or said: a stranger is given no pairing code and nobody hears of them, a
	// thread is not remembered and a bot's message is not counted (Opens)
	weighed bool
}

// What becomes of a message
type Verdict int

const (
	// It goes on to its session
	Allow Verdict = iota
	// It is dropped and nothing is said
	Ignore
	// It is dropped and the sender is told why
	Refuse
	// It is dropped and the sender is given a pairing code
	Pair
	// It is answered by the engine itself and goes no further, as /whoami is
	Answer
)

// What the engine decided about one message
type Decision struct {
	Verdict Verdict
	// What to answer the sender, empty for nothing: the refusal, the pairing code with how to have it approved, or the engine's answer
	Reply string
	// Why, in a few words for the log
	Why string
	// Someone let in wrote it and it was dropped only for not naming the bot, so the history of the chat may still keep it
	Unaddressed bool
	// A message let in named the bot or was written to it alone, so whoever wrote it waits for a reply
	Named bool
	// The commands the sender of a command let in may run where they wrote it, by name without the slash, where the commands are limited
	// for them; nil where they may run every one
	Commands []string
}

// What of access a chat app has, which decides the settings its section lists
type Shape struct {
	// Start of the environment variables that set them, such as TELEGRAM
	Env string
	// The app has chats of several people
	Groups bool
	// People can name the bot in them
	Mentions bool
	// Other bots can write to the bot
	Bots bool
	// People hold roles a rule can name, as on Discord
	Roles bool
	// What a person's id looks like there, for the settings' help, such as "a phone number with its country code"
	ID string
	// What a stranger gets there while the profile says nothing of the app, such as Ignore on an app that must never answer strangers on
	// its own. The choice every app shares when empty
	Strangers string
	// Whoever reaches the bot there was let in by the app itself, such as a room only its members post in or a relay that checks who
	// writes before it passes a message on: every sender counts as let in, no stranger is given a code and the settings list no people
	Trusted bool
}

// A chat app as the engine names it to people
type App struct {
	// Name its settings sit under, and what a person calls it
	Name, Title string
	Shape       Shape
	// The profile has it turned on and set up, so people can write to it
	On bool
}

// The engine that decides who may write to the chat apps of every profile, and keeps the people each profile let in
type Access struct {
	config *config.Config
	// The time now
	now func() time.Time

	mu sync.Mutex
	// What lists the chat apps of a profile, nil before the host of the apps said
	apps func(cfg *config.Config) []App
	// What tells the person on a profile something in icebath, nil for nothing
	tell func(profile, text string)
	// What posts a line in the chat an address names on an app of a profile, the home chat of the app for none; nil for nothing
	post func(ctx context.Context, cfg *config.Config, platform, address, text string) error
	// What each profile keeps, by its folder
	stores map[string]*store
	// Messages of bots each chat brought lately
	loops map[chatKey]*loop
	swept time.Time
	// Strangers the person was told of, oldest first
	told []string
	// Patterns that count as naming the bot, compiled, by the list they were written as
	words map[string][]*regexp.Regexp
}

// Makes the engine over the settings of every profile
func New(cfg *config.Config) *Access {
	return &Access{config: cfg, now: time.Now, stores: map[string]*store{}, loops: map[chatKey]*loop{}, words: map[string][]*regexp.Regexp{}}
}

// Has the engine name the chat apps by what the host of the apps says of them
func (a *Access) Listing(apps func(cfg *config.Config) []App) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.apps = apps
}

// Has the engine tell the person on a profile when a stranger writes
func (a *Access) Telling(tell func(profile, text string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tell = tell
}

// Has the engine post in the chats of the apps through what posts a line in the chat an address names on an app of a profile, the home
// chat of the app for none, and fails where this icebath holds no connection to the app: someone just approved is told so in the chat
// their pairing code was given in, and the person in the home chat of the app hears of a stranger who got no code
func (a *Access) Answering(post func(ctx context.Context, cfg *config.Config, platform, address, text string) error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.post = post
}

// Chat apps of the profile of the settings, none before the host of the apps said
func (a *Access) Apps(cfg *config.Config) []App {
	a.mu.Lock()
	apps := a.apps
	a.mu.Unlock()
	if apps == nil {
		return nil
	}
	return apps(cfg)
}

// What a person calls the app of the name
func (a *Access) Title(cfg *config.Config, name string) string {
	return Titles(a.Apps(cfg))(name)
}

// What a person calls each app of the list by its name, for one listing that names many: the title of the first of the name that has one,
// else the name made a title
func Titles(apps []App) func(name string) string {
	titles := make(map[string]string, len(apps))
	for _, app := range apps {
		if _, ok := titles[app.Name]; !ok && app.Title != "" {
			titles[app.Name] = app.Title
		}
	}
	return func(name string) string {
		if title, ok := titles[name]; ok {
			return title
		}
		return strs.Capital(name)
	}
}

// Name of an app as its settings and the people kept for it go by
func normal(platform string) string {
	return strings.ToLower(strings.TrimSpace(platform))
}

// What the profile of the settings keeps of who may write
func (a *Access) store(cfg *config.Config) *store {
	dir := Folder(cfg)
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.stores[dir]
	if s == nil {
		s = &store{dir: dir, reads: map[string]read{}}
		a.stores[dir] = s
	}
	return s
}

// The people the profile let in and shut out. A file that does not read lets nobody in, and says so in the log
func (a *Access) people(cfg *config.Config) people {
	held, err := a.store(cfg).people()
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).
			Msg("The people let in on chat apps could not be read, so only the settings let anyone in")
	}
	return held
}

// Decides what becomes of a message that arrived on a chat app of the profile of the settings, and says in the log why one was not let in
func (a *Access) Admit(ctx context.Context, cfg *config.Config, request Request) Decision {
	decision := a.admit(ctx, cfg, request)
	switch decision.Verdict {
	case Allow, Answer:
	case Pair:
		log.Info().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("user", request.User).Str("name", tidy(request.Name)).
			Str("outcome", decision.Why).Msg("A stranger wrote to a chat app")
	case Refuse:
		log.Info().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("user", request.User).Str("name", tidy(request.Name)).
			Str("why", decision.Why).Msg("A message of a chat app was refused")
	default:
		log.Debug().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("chat", request.Chat).Str("user", request.User).
			Str("why", decision.Why).Msg("A message of a chat app was dropped")
	}
	return decision
}

// Whether the profile lets whoever wrote in the chat talk to the agent there, with nothing kept, counted or said. A message read from
// the history of a chat is weighed by it, so what a stranger wrote is shown to the agent as a stranger's
func (a *Access) Trusts(cfg *config.Config, request Request) bool {
	app := normal(request.Platform)
	if app == "" || !config.Named(app) {
		return false
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	who := known(append([]string{request.User}, request.Aliases...)...)
	chat := places(request.Chat, request.ChatAliases...)
	several := request.Kind == Group || request.Kind == Channel
	held := a.people(cfg)
	if p.blocked(held, who) {
		return false
	}
	rule := p.rule(chat, request.Thread)
	gate := p.gate(rule, several)
	if several && p.closed(who, rule, gate) != "" {
		return false
	}
	switch {
	case request.Bot:
		return p.choice(accessconfig.AllowBots, accessconfig.BotsNone) != accessconfig.BotsNone ||
			listed(p, held, who, rule, several, nil, false) != ""
	case request.Trusted:
		return true
	}
	return p.admits(held, who, chat, rule, gate, several, request.Roles) != ""
}

// Whether a message of the person that turned to the bot in the chat would be let in, as Admit weighs one, with nothing kept, counted or
// said: what the host of the apps asks before it readies the session of a chat a person opened without writing there yet
func (a *Access) Opens(ctx context.Context, cfg *config.Config, request Request) bool {
	request.Mentioned, request.Text, request.weighed = true, "", true
	return a.admit(ctx, cfg, request).Verdict == Allow
}

// What becomes of the message, with why
func (a *Access) admit(ctx context.Context, cfg *config.Config, request Request) Decision {
	app := normal(request.Platform)
	if app == "" || !config.Named(app) {
		return Decision{Verdict: Ignore, Why: "the message names no chat app"}
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	who := known(append([]string{request.User}, request.Aliases...)...)
	chat := places(request.Chat, request.ChatAliases...)
	several := request.Kind == Group || request.Kind == Channel
	held := a.people(cfg)

	if p.blocked(held, who) {
		return Decision{Verdict: Ignore, Why: "the sender is blocked"}
	}
	if chat.listed(p.list(accessconfig.IgnoredChats)) {
		return Decision{Verdict: Ignore, Why: "the chat is ignored"}
	}
	if topical(p.list(accessconfig.IgnoredTopics), chat, request.Thread) {
		return Decision{Verdict: Ignore, Why: "the topic is ignored"}
	}
	rule := p.rule(chat, request.Thread)
	gate := p.gate(rule, several)
	named := request.Mentioned || !several || a.worded(p.list(accessconfig.MentionWords), request.Text)
	if several {
		if why := p.closed(who, rule, gate); why != "" {
			return Decision{Verdict: Ignore, Why: why}
		}
		switch {
		case gate == "" && p.choice(accessconfig.GroupPolicy, accessconfig.Allowlist) == accessconfig.Disabled:
			return Decision{Verdict: Ignore, Why: "chats of several people are off"}
		case request.Others && !request.Mentioned && p.toggle(accessconfig.ExclusiveMentions, true):
			return Decision{Verdict: Ignore, Why: "the message names other bots"}
		}
		if answered := p.list(accessconfig.AllowedChats); len(answered) > 0 && !chat.listed(answered) &&
			!(named && p.on(accessconfig.Guests)) {
			return Decision{Verdict: Ignore, Why: "the chat is not one of those answered in"}
		}
		if topics := p.list(accessconfig.AllowedTopics); len(topics) > 0 && !topical(topics, chat, request.Thread) {
			return Decision{Verdict: Ignore, Why: "the topic is not one of those answered in"}
		}
	} else if p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Disabled {
		return Decision{Verdict: Ignore, Why: "direct chats are off"}
	}

	why := ""
	switch {
	case request.Bot:
		// A bot is answered when the app answers bots, or when a list names that very bot: what lets every person in lets no bot in
		switch mode := p.choice(accessconfig.AllowBots, accessconfig.BotsNone); {
		case mode == accessconfig.BotsAll, mode == accessconfig.BotsMentions && named:
			why = "other bots are answered"
		default:
			if why = listed(p, held, who, rule, several, nil, false); why != "" {
				break
			}
			if mode == accessconfig.BotsMentions {
				return Decision{Verdict: Ignore, Why: "a bot wrote without naming the bot"}
			}
			return Decision{Verdict: Ignore, Why: "other bots are not answered"}
		}
	case request.Trusted:
		why = "the app lets in only who may write"
	default:
		if why = p.admits(held, who, chat, rule, gate, several, request.Roles); why != "" {
			break
		}
		// A stranger is given a pairing code only where it reaches them alone, only when the app told who they are, and never for a
		// message that is only weighed
		if several || strings.TrimSpace(request.User) == "" || request.weighed {
			return Decision{Verdict: Ignore, Why: "the sender is not let in"}
		}
		return a.stranger(ctx, p, request, who)
	}

	if several && !named && p.needsMention(chat, rule, request.Thread) &&
		!(request.Thread != "" && !p.on(accessconfig.ThreadMention) && (request.Joined || a.joined(cfg, app, request.Chat, request.Thread))) {
		return Decision{Verdict: Ignore, Why: "the message does not name the bot", Unaddressed: !request.Bot}
	}
	if request.Bot && !request.weighed && !a.loopAdmits(cfg, app, request.Chat) {
		return Decision{Verdict: Ignore, Why: "bots keep answering each other in the chat"}
	}
	if several && request.Thread != "" && named && !request.weighed {
		a.Engage(ctx, cfg, app, request.Chat, request.Thread)
	}
	var commands []string
	if command := commanded(request.Text); command != "" && !request.Bot {
		limited, all, allowed := p.commands(who, several)
		switch {
		case command == whoami:
			return Decision{Verdict: Answer, Reply: a.identity(p, request, several, limited, all, allowed), Why: "the sender asked who they are"}
		case limited && !all && !slices.Contains(floor, command) && !slices.Contains(allowed, command):
			return Decision{Verdict: Refuse, Reply: refusal(command, allowed), Why: "the sender may not run /" + command + " there"}
		}
		// What lists the commands, such as /help, lists those the sender may run alone
		if limited && !all {
			commands = permitted(allowed)
		}
	}
	return Decision{Verdict: Allow, Why: why, Named: named, Commands: commands}
}

// Remembers that the bot takes part in a thread of a chat, so what is written there needs the bot named no more. The host of the apps
// says so when the bot answers into a thread, and the engine itself when a message in a thread names the bot
func (a *Access) Engage(ctx context.Context, cfg *config.Config, platform, chat, id string) {
	if chat == "" || id == "" || !cfg.Exists(cfg.Profile()) {
		return
	}
	if err := a.store(cfg).join(ctx, normal(platform), chat, id, a.now()); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("app", platform).Err(err).Msg("A thread the bot takes part in could not be remembered")
	}
}

// Whether the bot is remembered to take part in the thread of the chat
func (a *Access) joined(cfg *config.Config, app, chat, id string) bool {
	_, ok := a.store(cfg).joined(app, chat, id)
	return ok
}

// Whether a list of the app, of every app or of the people the profile shut out names the sender
func (p policy) blocked(held people, who names) bool {
	return len(who) > 0 && (who.listed(p.list(accessconfig.BlockFrom)) || who.listed(entries(p.cfg.Get(accessconfig.BlockedUsers))) ||
		among(held.Blocked[p.app], who) >= 0)
}

// Why the rule of a chat of several people shuts the sender out, empty when it does not: its list of people the bot never answers there
// names them, or the rule closes the chat to everyone but the approvers
func (p policy) closed(who names, rule map[string]any, gate string) string {
	switch {
	case len(who) > 0 && who.listed(entries(rule[accessconfig.RuleBlockFrom])):
		return "the sender is blocked in the chat"
	case gate == accessconfig.Disabled && !p.approver(who):
		return "the rule of the chat closes it"
	}
	return ""
}

// Why the person who wrote is let in where they wrote, empty when nothing lets them in: an approver always is, a chat whose rule lets in
// the approvers alone lets in nobody else, and otherwise what lets everyone in there or a list that names them
func (p policy) admits(held people, who, chat names, rule map[string]any, gate string, several bool, roles []string) string {
	switch {
	case p.approver(who):
		return "the sender is an approver"
	case several && gate == accessconfig.Approvers:
		return ""
	}
	return cmp.Or(p.open(chat, gate, several), listed(p, held, who, rule, several, roles, true))
}

// Why everyone is let in where a message was written, empty when not everyone is: the rule of the chat itself, which also keeps what lets
// everyone in elsewhere out of a chat it limits, then the switches that let everyone in on the app or on every app, and what opens direct
// chats, chats of several people or the chat
func (p policy) open(chat names, gate string, several bool) string {
	switch {
	case gate == accessconfig.Open:
		return "the rule of the chat opens it"
	case gate != "":
		return ""
	case p.on(accessconfig.AllowEveryone) || on(p.cfg.Get(accessconfig.AllowAll)):
		return "everyone is let in"
	case several && p.choice(accessconfig.GroupPolicy, accessconfig.Allowlist) == accessconfig.Open:
		return "chats of several people are open"
	case several && chat.listed(p.list(accessconfig.OpenChats)):
		return "the chat is open"
	case !several && p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Open:
		return "direct chats are open"
	}
	return ""
}

// Why the sender themselves is let in, empty when nothing names them: the lists of the app and of every app, the people the profile
// approved, and in a chat of several people the lists for such chats and for that chat, then the roles the sender holds. A star in a
// list names everyone unless star is false, as for a bot, which only an entry of its own names
func listed(p policy, held people, who names, rule map[string]any, several bool, roles []string, star bool) string {
	in := func(list []string) bool {
		if star {
			return who.listed(list)
		}
		return len(who.among(list)) > 0
	}
	switch {
	case len(who) == 0:
		return ""
	case in(p.list(accessconfig.AllowFrom)):
		return "the sender is listed for the app"
	case in(entries(p.cfg.Get(accessconfig.AllowedUsers))):
		return "the sender is listed for every app"
	case among(held.Approved[p.app], who) >= 0:
		return "the sender was approved"
	case several && in(p.list(accessconfig.GroupAllowFrom)):
		return "the sender is listed for chats of several people"
	case several && in(entries(rule[accessconfig.RuleAllowFrom])):
		return "the sender is listed for the chat"
	case holds(roles, p.list(accessconfig.AllowedRoles)):
		return "the sender holds a role that is let in"
	}
	return ""
}

// Whether any role held is one of those listed, by its id or its name in any case
func holds(roles, listed []string) bool {
	if len(roles) == 0 || len(listed) == 0 {
		return false
	}
	return known(roles...).listed(listed)
}

// Place of the person among the list that the names answer to, -1 for none. A person is found by the id they were added under
func among(list []Person, who names) int {
	for i, person := range list {
		if who.is(person.User) {
			return i
		}
	}
	return -1
}

// Everything a chat is known by: its names, each with and without the hash a channel's name is written with
func places(chat string, aliases ...string) names {
	out := known(append([]string{chat}, aliases...)...)
	for _, form := range out.sorted() {
		if bare, ok := strings.CutPrefix(form, "#"); ok {
			out[bare] = true
		} else {
			out["#"+form] = true
		}
	}
	delete(out, "")
	return out
}
