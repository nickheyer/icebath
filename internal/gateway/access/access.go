// Package access enforces chat app access control for profiles: allowlists, pairing approvals,
// chat/topic filters, mention requirements, bot admission, command permissions, and bot-loop protection.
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
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Chat kind identifiers recorded on sessions.
const (
	// Direct represents a 1:1 conversation with the bot.
	Direct = "dm"
	// Group represents a multi-user group chat.
	Group = "group"
	// Channel represents a workspace or server channel such as a Slack channel.
	Channel = "channel"
)

// local lists interactive local session sources (desktop, terminal chat, one-shot, editor ACP).
// Background agents, schedules, chat apps, and custom sources are excluded.
var local = []string{"", "tui", "cli", "oneshot", "local", "desktop", "acp"}

// Local reports whether source is an interactive local user surface rather than a remote chat app.
func Local(source string) bool {
	return slices.Contains(local, strings.ToLower(strings.TrimSpace(source)))
}

// Request describes an incoming chat message and its sender/chat metadata.
type Request struct {
	// Platform is the normalized chat app name (such as "telegram").
	Platform string
	// Chat is the chat ID on the platform.
	Chat string
	// Kind is Direct, Group, or Channel.
	Kind string
	// Thread is the topic or thread ID within the chat, or empty if none.
	Thread string
	// User is the primary sender ID on the platform.
	User string
	// Aliases lists alternate sender IDs such as handles, phone numbers, or email addresses.
	Aliases []string
	// Name is the sender's display name.
	Name string
	// Bot indicates the sender is another bot.
	Bot bool
	// Mentioned indicates the message explicitly mentions the bot or replies to it.
	Mentioned bool
	// Roles lists sender role IDs or names on platforms with role-based access (e.g. Discord).
	Roles []string
	// ChatAliases lists alternate chat identifiers such as channel names or parent chat IDs.
	ChatAliases []string
	// Text is the message body inspected for mention patterns and leading slash commands.
	Text string
	// Joined indicates the platform reports the bot is already participating in the thread.
	Joined bool
	// Others indicates the message mentions other bots instead of this bot.
	Others bool
	// Trusted indicates the platform enforces its own access control and pre-authorizes senders.
	Trusted bool

	// weighed enables dry-run evaluation without recording pairing requests, threads, or loop counts.
	weighed bool
}

// Verdict is the access decision for an incoming message.
type Verdict int

const (
	// Allow forwards the message to its chat session.
	Allow Verdict = iota
	// Ignore drops the message silently.
	Ignore
	// Refuse drops the message and sends Reply explaining why.
	Refuse
	// Pair drops the message and sends Reply containing a pairing code.
	Pair
	// Answer handles the command directly in the access engine (e.g. /whoami).
	Answer
)

// Decision holds the access verdict, optional reply text, diagnostic reason, and command restrictions.
type Decision struct {
	Verdict Verdict
	// Reply holds user-facing refusal, pairing invitation, or command output text when non-empty.
	Reply string
	// Why gives a short log reason for the decision.
	Why string
	// Unaddressed is true when an allowed user's group message was dropped only for lacking a mention.
	Unaddressed bool
	// Named is true when an allowed message was direct or addressed the bot.
	Named bool
	// Commands lists permitted command names without leading slashes when commands are restricted; nil means unrestricted.
	Commands []string
}

// Shape describes the capabilities and config metadata of a chat app for generating access settings.
type Shape struct {
	// Env is the environment variable prefix for this app's settings (e.g. "TELEGRAM").
	Env string
	// Groups indicates the app supports multi-user group chats or channels.
	Groups bool
	// Mentions indicates the app supports bot mentions.
	Mentions bool
	// Bots indicates other bots can message this bot.
	Bots bool
	// Roles indicates the app supports server roles (e.g. Discord).
	Roles bool
	// ID gives an example user ID format for setting help text.
	ID string
	// Strangers sets the default unapproved DM action for this app (falling back to the profile default if empty).
	Strangers string
	// Trusted indicates the platform authenticates access itself, omitting user allowlists and pairing.
	Trusted bool
}

// App describes a registered chat app and its current enabled state.
type App struct {
	// Name is the config section key and Title is the user-facing display name.
	Name, Title string
	Shape       Shape
	// On is true when the app is enabled and configured in the active profile.
	On bool
}

// Access evaluates chat app access rules and persists per-profile allowlists and pairing state.
type Access struct {
	config *config.Config
	// now supplies the current time (overridable in tests).
	now func() time.Time

	mu sync.Mutex
	// apps returns registered chat apps for a profile.
	apps func(cfg *config.Config) []App
	// tell surfaces pairing notifications inside icebath.
	tell func(profile, text string)
	// post delivers approval/stranger notices to a chat or home channel on a connected app.
	post func(ctx context.Context, cfg *config.Config, platform, address, text string) error
	// stores caches file stores keyed by profile pairing directory.
	stores map[string]*store
	// loops tracks recent bot message counts per chat for loop detection, and chains the exchange between bots in each chat.
	loops  map[chatKey]*loop
	chains map[chatKey]*chain
	swept  time.Time
	// commands resolves typed slash commands and their forms for command permissions, nil until Slashing hands it over.
	commands *slash.Registry
	// told deduplicates stranger notifications within this process, oldest first.
	told []string
	// words caches compiled mention regex slices by joined pattern key.
	words map[string][]*regexp.Regexp
	// changes carries pairing change signals to clients watching a profile's pending codes and approved people, nil until Changing.
	changes *hooks.Changes
}

// Changing hands over the carrier pairing changes are raised on, so clients fetch pending codes and approved people again instead of
// polling.
func (a *Access) Changing(changes *hooks.Changes) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.changes = changes
}

// paired tells clients watching profile's pairing state that a code was created, approved, rejected or expired, or a person was
// approved, blocked or removed.
func (a *Access) paired(profile string) {
	a.mu.Lock()
	changes := a.changes
	a.mu.Unlock()
	changes.Raise(hooks.Change{Topic: hooks.ChangedPairing, Profile: profile})
}

// New creates an Access engine backed by cfg.
func New(cfg *config.Config) *Access {
	return &Access{config: cfg, now: time.Now, stores: map[string]*store{}, loops: map[chatKey]*loop{}, chains: map[chatKey]*chain{},
		words: map[string][]*regexp.Regexp{}}
}

// Slashing hands over the slash command registry, so command permissions know a command by its aliases and a form of a command by
// the form's own name.
func (a *Access) Slashing(registry *slash.Registry) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.commands = registry
}

// Listing sets the callback used to discover registered chat apps for a profile.
func (a *Access) Listing(apps func(cfg *config.Config) []App) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.apps = apps
}

// Telling sets the callback used to display in-app notifications for a profile.
func (a *Access) Telling(tell func(profile, text string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tell = tell
}

// Answering sets the callback used to deliver approval and stranger notices to connected chat apps.
func (a *Access) Answering(post func(ctx context.Context, cfg *config.Config, platform, address, text string) error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.post = post
}

// Apps returns the chat apps registered for cfg, or nil before Listing is set.
func (a *Access) Apps(cfg *config.Config) []App {
	a.mu.Lock()
	apps := a.apps
	a.mu.Unlock()
	if apps == nil {
		return nil
	}
	return apps(cfg)
}

// Title returns the user-facing display name for the chat app.
func (a *Access) Title(cfg *config.Config, name string) string {
	return Titles(a.Apps(cfg))(name)
}

// Titles returns a lookup from app name to display title, falling back to capitalized name.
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

// normal returns the canonical lowercase app key.
func normal(platform string) string {
	return strings.ToLower(strings.TrimSpace(platform))
}

// store returns or initializes the access store for cfg's active profile.
func (a *Access) store(cfg *config.Config) *store {
	dir := Folder(cfg)
	a.mu.Lock()
	defer a.mu.Unlock()
	s := a.stores[dir]
	if s == nil {
		s = &store{dir: dir, reads: map[string]read{}, owner: a, profile: cfg.Profile()}
		a.stores[dir] = s
	}
	return s
}

// people loads approved and blocked lists for the active profile, falling back to empty lists on read error.
func (a *Access) people(cfg *config.Config) people {
	held, err := a.store(cfg).people()
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).
			Msg("Failed to read approved chat app users; granting access from config only")
	}
	return held
}

// Admit evaluates an incoming chat message and logs non-allowed outcomes.
func (a *Access) Admit(ctx context.Context, cfg *config.Config, request Request) Decision {
	decision := a.admit(ctx, cfg, request)
	switch decision.Verdict {
	case Allow, Answer:
	case Pair:
		log.Info().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("user", request.User).Str("name", tidy(request.Name)).
			Str("outcome", decision.Why).Msg("Unapproved user messaged chat app")
	case Refuse:
		log.Info().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("user", request.User).Str("name", tidy(request.Name)).
			Str("why", decision.Why).Msg("Refused chat app message")
	default:
		log.Debug().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("chat", request.Chat).Str("user", request.User).
			Str("why", decision.Why).Msg("Dropped chat app message")
	}
	return decision
}

// Trusts reports whether the sender is allowed to talk to the agent in this chat without recording state.
// Used when reading chat history so messages from unapproved senders are labeled accordingly.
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
	case request.Bot || p.peer(who):
		return p.choice(accessconfig.AllowBots, accessconfig.BotsNone) != accessconfig.BotsNone ||
			listed(p, held, who, rule, several, nil, false) != ""
	case request.Trusted:
		return true
	}
	return p.admits(held, who, chat, rule, gate, several, request.Roles) != ""
}

// peer reports whether the app's Bot users list names the sender, which marks another bot on an app whose messages carry no bot flag.
func (p policy) peer(who names) bool {
	return len(who.among(p.list(accessconfig.BotUsers))) > 0
}

// Peer reports whether the Bot users setting of the chat app names the sender known by user and aliases as another bot.
func (a *Access) Peer(cfg *config.Config, platform, user string, aliases ...string) bool {
	app := normal(platform)
	if app == "" || !config.Named(app) {
		return false
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	return p.peer(known(append([]string{user}, aliases...)...))
}

// Opens reports whether an addressed message from this sender in this chat would be admitted,
// performing a dry-run without recording pairing state, threads, or loop counts.
// Used before preparing sessions for newly opened chats.
func (a *Access) Opens(ctx context.Context, cfg *config.Config, request Request) bool {
	request.Mentioned, request.Text, request.weighed = true, "", true
	return a.admit(ctx, cfg, request).Verdict == Allow
}

// admit evaluates access rules for a request and returns the Decision with a diagnostic reason.
func (a *Access) admit(ctx context.Context, cfg *config.Config, request Request) Decision {
	app := normal(request.Platform)
	if app == "" || !config.Named(app) {
		return Decision{Verdict: Ignore, Why: "missing chat app"}
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	who := known(append([]string{request.User}, request.Aliases...)...)
	chat := places(request.Chat, request.ChatAliases...)
	several := request.Kind == Group || request.Kind == Channel
	held := a.people(cfg)
	// A sender the Bot users setting names is another bot even on an app whose messages carry no bot flag.
	bot := request.Bot || p.peer(who)

	if p.blocked(held, who) {
		return Decision{Verdict: Ignore, Why: "sender is blocked"}
	}
	if chat.listed(p.list(accessconfig.IgnoredChats)) {
		return Decision{Verdict: Ignore, Why: "chat is ignored"}
	}
	if topical(p.list(accessconfig.IgnoredTopics), chat, request.Thread) {
		return Decision{Verdict: Ignore, Why: "topic is ignored"}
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
			return Decision{Verdict: Ignore, Why: "group chats are disabled"}
		case request.Others && !request.Mentioned && p.toggle(accessconfig.ExclusiveMentions, true):
			return Decision{Verdict: Ignore, Why: "message mentions other bots"}
		}
		if answered := p.list(accessconfig.AllowedChats); len(answered) > 0 && !chat.listed(answered) &&
			!(named && p.on(accessconfig.Guests)) {
			return Decision{Verdict: Ignore, Why: "chat is not in allowlist"}
		}
		if topics := p.list(accessconfig.AllowedTopics); len(topics) > 0 && !topical(topics, chat, request.Thread) {
			return Decision{Verdict: Ignore, Why: "topic is not in allowlist"}
		}
	} else if p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Disabled {
		return Decision{Verdict: Ignore, Why: "direct chats are disabled"}
	}

	why := ""
	switch {
	case bot:
		// Bots require explicit bot admission or explicit ID listing; allow-all user toggles do not admit bots.
		switch mode := p.choice(accessconfig.AllowBots, accessconfig.BotsNone); {
		case mode == accessconfig.BotsAll, mode == accessconfig.BotsMentions && named:
			why = "bots are allowed"
		default:
			if why = listed(p, held, who, rule, several, nil, false); why != "" {
				break
			}
			if mode == accessconfig.BotsMentions {
				return Decision{Verdict: Ignore, Why: "bot message did not mention the bot"}
			}
			return Decision{Verdict: Ignore, Why: "bots are disabled"}
		}
	case request.Trusted:
		why = "app enforces access control"
	default:
		if why = p.admits(held, who, chat, rule, gate, several, request.Roles); why != "" {
			break
		}
		// Pairing codes require direct messages, a non-empty sender ID, and a non-dry-run request.
		if several || strings.TrimSpace(request.User) == "" || request.weighed {
			return Decision{Verdict: Ignore, Why: "sender is not approved"}
		}
		return a.stranger(ctx, p, request, who)
	}

	if several && !named && p.needsMention(chat, rule, request.Thread) &&
		!(request.Thread != "" && !p.on(accessconfig.ThreadMention) && (request.Joined || a.joined(cfg, app, request.Chat, request.Thread))) {
		return Decision{Verdict: Ignore, Why: "message does not mention the bot", Unaddressed: !bot}
	}
	if bot && !request.weighed && !a.loopAdmits(cfg, app, request.Chat) {
		return Decision{Verdict: Ignore, Why: "bot loop detected in chat"}
	}
	if several && request.Thread != "" && named && !request.weighed {
		a.Engage(ctx, cfg, app, request.Chat, request.Thread)
	}
	return a.authorizeCommand(cfg, p, request, who, several, bot, why, named)
}

// Authorize re-evaluates command authorization and mention addressing after a message's text changes (such as after voice-room
// transcription or claiming a parked voice message), without re-recording pairing state, thread engagement, or bot-loop counts.
func (a *Access) Authorize(cfg *config.Config, request Request, decision Decision) Decision {
	app := normal(request.Platform)
	if app == "" || !config.Named(app) {
		return Decision{Verdict: Ignore, Why: "missing chat app"}
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	who := known(append([]string{request.User}, request.Aliases...)...)
	several := request.Kind == Group || request.Kind == Channel
	bot := request.Bot || p.peer(who)
	named := decision.Named || request.Mentioned || !several || a.worded(p.list(accessconfig.MentionWords), request.Text)
	checked := a.authorizeCommand(cfg, p, request, who, several, bot, decision.Why, named)
	switch checked.Verdict {
	case Allow, Answer:
	case Refuse:
		log.Info().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("user", request.User).Str("name", tidy(request.Name)).
			Str("why", checked.Why).Msg("Refused chat app message")
	default:
		log.Debug().Str("profile", cfg.Profile()).Str("app", request.Platform).Str("chat", request.Chat).Str("user", request.User).
			Str("why", checked.Why).Msg("Dropped chat app message")
	}
	return checked
}

// authorizeCommand enforces command permissions and handles /whoami for an already-admitted sender.
func (a *Access) authorizeCommand(cfg *config.Config, p policy, request Request, who names, several, bot bool, why string,
	named bool) Decision {
	// A bot's command passes the same restrictions as a person's. A bot is never answered here, since in a room of bots a visible
	// refusal or identity reply becomes the next bot's input.
	var commands []string
	if command := commanded(request.Text); command != "" {
		limited, all, allowed := p.commands(who, several)
		if command == whoami {
			if bot {
				return Decision{Verdict: Ignore, Why: "bot asked /whoami"}
			}
			return Decision{Verdict: Answer, Reply: a.identity(p, request, several, limited, all, allowed), Why: "handled /whoami"}
		}
		// A form of a command is permitted under its own name, apart from the rest of the command, and an alias under its command's.
		if limited && !all {
			if shown, ok := a.permits(cfg, command, request.Text, allowed); !ok {
				if bot {
					return Decision{Verdict: Ignore, Why: "bot not permitted to run " + shown}
				}
				return Decision{Verdict: Refuse, Reply: refusal(shown, allowed), Why: "sender not permitted to run " + shown}
			}
		}
		// Restrict advertised command lists (such as /help) to the sender's permitted commands.
		if limited && !all {
			commands = permitted(allowed)
		}
	}
	return Decision{Verdict: Allow, Why: why, Named: named, Commands: commands}
}

// Engage records bot participation in a chat thread so future messages there no longer require a mention.
// Called by the chat host when replying in a thread or by Admit when a thread message addresses the bot.
func (a *Access) Engage(ctx context.Context, cfg *config.Config, platform, chat, id string) {
	if chat == "" || id == "" || !cfg.Exists(cfg.Profile()) {
		return
	}
	if err := a.store(cfg).join(ctx, normal(platform), chat, id, a.now()); err != nil {
		log.Warn().Str("profile", cfg.Profile()).Str("app", platform).Err(err).Msg("Failed to record thread participation")
	}
}

// joined reports whether bot participation is recorded for the chat thread.
func (a *Access) joined(cfg *config.Config, app, chat, id string) bool {
	_, ok := a.store(cfg).joined(app, chat, id)
	return ok
}

// blocked reports whether the sender appears in the app, global, or stored blocklists.
func (p policy) blocked(held people, who names) bool {
	return len(who) > 0 && (who.listed(p.list(accessconfig.BlockFrom)) || who.listed(entries(p.cfg.Get(accessconfig.BlockedUsers))) ||
		among(held.Blocked[p.app], who) >= 0)
}

// closed returns the block or closure reason if a group rule excludes the sender, or empty otherwise.
func (p policy) closed(who names, rule map[string]any, gate string) string {
	switch {
	case len(who) > 0 && who.listed(entries(rule[accessconfig.RuleBlockFrom])):
		return "sender is blocked in chat"
	case gate == accessconfig.Disabled && !p.approver(who):
		return "chat is disabled by rule"
	}
	return ""
}

// admits returns the reason the sender is authorized in this context, or empty if unauthorized.
// Approvers are always admitted; Approvers-only chat rules admit nobody else.
func (p policy) admits(held people, who, chat names, rule map[string]any, gate string, several bool, roles []string) string {
	switch {
	case p.approver(who):
		return "sender is an approver"
	case several && gate == accessconfig.Approvers:
		return ""
	}
	return cmp.Or(p.open(chat, gate, several), listed(p, held, who, rule, several, roles, true))
}

// open returns the reason access is open to all senders in this context, or empty if restricted.
func (p policy) open(chat names, gate string, several bool) string {
	switch {
	case gate == accessconfig.Open:
		return "chat is open by rule"
	case gate != "":
		return ""
	case p.on(accessconfig.AllowEveryone) || on(p.cfg.Get(accessconfig.AllowAll)):
		return "all users are allowed"
	case several && p.choice(accessconfig.GroupPolicy, accessconfig.Allowlist) == accessconfig.Open:
		return "group chats are open"
	case several && chat.listed(p.list(accessconfig.OpenChats)):
		return "chat is open"
	case !several && p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Open:
		return "direct chats are open"
	}
	return ""
}

// listed returns the reason a sender or their role matches an allowlist, or empty if unmatched.
// When star is false (e.g. for bots), "*" wildcards are ignored and explicit matches are required.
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
		return "sender is in app allowlist"
	case in(entries(p.cfg.Get(accessconfig.AllowedUsers))):
		return "sender is in global allowlist"
	case among(held.Approved[p.app], who) >= 0:
		return "sender is approved"
	case several && in(p.list(accessconfig.GroupAllowFrom)):
		return "sender is in group allowlist"
	case several && in(entries(rule[accessconfig.RuleAllowFrom])):
		return "sender is in chat allowlist"
	case holds(roles, p.list(accessconfig.AllowedRoles)):
		return "sender has an allowed role"
	}
	return ""
}

// holds reports whether any sender role matches the allowed roles list.
func holds(roles, listed []string) bool {
	if len(roles) == 0 || len(listed) == 0 {
		return false
	}
	return known(roles...).listed(listed)
}

// among returns the index of the first entry in list matching who by normalized user ID, or -1.
func among(list []Person, who names) int {
	for i, person := range list {
		if who.is(person.User) {
			return i
		}
	}
	return -1
}

// places returns all normalized chat identifiers, expanding channel names both with and without "#".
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
