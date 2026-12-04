package access

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What the settings of a profile say of who may write to one of its chat apps, read as a message asks
type policy struct {
	cfg *config.Config
	// Name of the app, and the section of its own settings
	app  string
	view config.View
}

// Items of a list setting of the app
func (p policy) list(name string) []string {
	return entries(p.view.Get(name))
}

// Whether a toggle of the app is on
func (p policy) on(name string) bool {
	return on(p.view.Get(name))
}

// Value of a choice of the app in lower case, the fallback when it holds none
func (p policy) choice(name, fallback string) string {
	if value := strings.ToLower(strings.TrimSpace(cast.ToString(p.view.Get(name)))); value != "" {
		return value
	}
	return fallback
}

// Whether a toggle of the app is on, the fallback while the app's settings have none of it
func (p policy) toggle(name string, fallback bool) bool {
	if held := p.view.Get(name); held != nil {
		return on(held)
	}
	return fallback
}

// What the rule of a chat of several people says of who may write there, in lower case: Open, Allowlist, Disabled or Approvers, empty for
// a chat of one person or a rule that says none
func (p policy) gate(rule map[string]any, several bool) string {
	if !several {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cast.ToString(rule[accessconfig.RulePolicy])))
}

// Whether one of the names is listed as an approver of the app, by the name of the app, a colon and the id. An entry that names no app
// counts on none, since one id may be two people on two apps
func (p policy) approver(who names) bool {
	if p.app == "" || len(who) == 0 {
		return false
	}
	for _, entry := range entries(p.cfg.Get(accessconfig.Admins)) {
		if app, id, ok := strings.Cut(entry, ":"); ok && normal(app) == p.app && who.is(id) {
			return true
		}
	}
	return false
}

// Rules the app keeps for the chat itself: each is what the entry of the topic says, one written as the chat and the topic with a colon
// between or as the topic alone, otherwise what the entry a name of the chat answers to says, otherwise what the entry written as a star
// says
func (p policy) rule(chat names, thread string) map[string]any {
	rules, _ := p.view.Get(accessconfig.ChatRules).(map[string]any)
	return ruleIn(rules, chat, thread)
}

// ruleIn layers the table's rules that apply to the chat and the thread, the narrowest last.
func ruleIn(rules map[string]any, chat names, thread string) map[string]any {
	var every, whole, topic, exact map[string]any
	for _, name := range slices.Sorted(maps.Keys(rules)) {
		rule, ok := rules[name].(map[string]any)
		switch {
		case !ok:
		case strings.TrimSpace(name) == "*":
			every = rule
		case chat.is(name):
			if whole == nil {
				whole = rule
			}
		case strings.Contains(name, ":") && topical([]string{name}, chat, thread):
			if exact == nil {
				exact = rule
			}
		case topical([]string{name}, chat, thread):
			if topic == nil {
				topic = rule
			}
		}
	}
	out := map[string]any{}
	for _, layer := range []map[string]any{every, whole, topic, exact} {
		for field, value := range layer {
			if said(field, value) {
				out[field] = value
			}
		}
	}
	return out
}

// Whether a field of a chat's rules says anything: one of its choices for a field with choices, otherwise text that is not blank, a list or
// a table that holds something, or any other value
func said(field string, value any) bool {
	choice := strings.ToLower(strings.TrimSpace(cast.ToString(value)))
	switch field {
	case accessconfig.RuleSilence:
		return choice == accessconfig.May || choice == accessconfig.MayNot
	case accessconfig.RuleMention:
		return choice == accessconfig.Always || choice == accessconfig.Never
	case accessconfig.RulePolicy:
		return slices.Contains([]string{accessconfig.Open, accessconfig.Allowlist, accessconfig.Disabled, accessconfig.Approvers}, choice)
	}
	switch value := value.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(value) != ""
	case []any:
		return len(value) > 0
	case []string:
		return len(value) > 0
	case map[string]any:
		return len(value) > 0
	}
	return true
}

// What the profile has the agent do in one chat besides answering there
type ChatRules struct {
	// What the agent is told in the chat on top of what every session is told
	Instructions string
	// Skills the sessions of the chat load
	Skills []string
	// The provider and the model that answer in the chat, either empty for the one new sessions use
	Provider, Model string
	// Whether the agent may leave a message of the chat without a reply: May, MayNot, or empty for only those that do not name the bot
	Silence string
	// Writable lists the folders the chat's sessions change without asking, besides the session's folder.
	Writable []string
}

// The rules the profile of the settings keeps for the chat of an app, and for the topic of it when the message is in one
func (a *Access) Rules(cfg *config.Config, platform, chat, thread string, aliases ...string) ChatRules {
	app := normal(platform)
	if app == "" || !config.Named(app) {
		return ChatRules{}
	}
	view := cfg.View(gatewayconfig.Platform(app))
	p := policy{cfg: cfg, app: app, view: view}
	rule := p.rule(places(chat, aliases...), thread)
	text := func(field string) string { return strings.TrimSpace(cast.ToString(rule[field])) }
	// The settings drop a Writable entry that is not a full path, so the folders come as written and the file tools fence the rest
	stored, _ := view.Stored(accessconfig.ChatRules).(map[string]any)
	rules := ChatRules{Instructions: text(accessconfig.RuleInstructions), Skills: entries(rule[accessconfig.RuleSkills]),
		Provider: text(accessconfig.RuleProvider), Model: text(accessconfig.RuleModel),
		Writable: p.written(accessconfig.RuleWritable, ruleIn(stored, places(chat, aliases...), thread)[accessconfig.RuleWritable])}
	if silence := strings.ToLower(text(accessconfig.RuleSilence)); silence == accessconfig.May || silence == accessconfig.MayNot {
		rules.Silence = silence
	}
	return rules
}

// Whether a message in the chat must name the bot to be answered: what the chat's own rule says, otherwise never in the chats and topics
// that are free of it and always in the chats that are listed as needing it, otherwise what the app's setting says
func (p policy) needsMention(chat names, rule map[string]any, thread string) bool {
	switch strings.ToLower(strings.TrimSpace(cast.ToString(rule[accessconfig.RuleMention]))) {
	case accessconfig.Always:
		return true
	case accessconfig.Never:
		return false
	}
	switch {
	case chat.listed(p.list(accessconfig.MentionChats)):
		return true
	case chat.listed(p.list(accessconfig.FreeChats)), topical(p.list(accessconfig.FreeTopics), chat, thread):
		return false
	}
	return p.on(accessconfig.RequireMention)
}

// What a stranger gets for writing to the app directly: what the app's own setting says, otherwise what the setting of every app says when
// it is not the pairing code, otherwise what the policy of direct chats comes to. Under the automatic policy a stranger is given a code
// only while no list of the profile names anyone, since a profile that lists its people wants no one else
func (p policy) strangers() string {
	if own := p.choice(accessconfig.AppStrangers, ""); own == accessconfig.Pair || own == accessconfig.Ignore || own == accessconfig.Decline {
		return own
	}
	if shared := strings.ToLower(strings.TrimSpace(cast.ToString(p.cfg.Get(accessconfig.Strangers)))); shared == accessconfig.Ignore ||
		shared == accessconfig.Decline {
		return shared
	}
	switch p.choice(accessconfig.DirectPolicy, accessconfig.Auto) {
	case accessconfig.Pairing:
		return accessconfig.Pair
	case accessconfig.Allowlist, accessconfig.Disabled:
		return accessconfig.Ignore
	}
	if len(p.list(accessconfig.AllowFrom)) > 0 || len(entries(p.cfg.Get(accessconfig.AllowedUsers))) > 0 ||
		len(p.list(accessconfig.GroupAllowFrom)) > 0 || len(p.list(accessconfig.OpenChats)) > 0 || len(p.list(accessconfig.AllowedRoles)) > 0 {
		return accessconfig.Ignore
	}
	return accessconfig.Pair
}

// Entries of a field of the chat rules as the settings file writes it: its list, or its text split as the field splits a list written as
// one text
func (p policy) written(field string, value any) []string {
	if text, isText := value.(string); isText {
		if _, rules, ok := p.cfg.Setting(p.view.Key(accessconfig.ChatRules)); ok && rules.Entry != nil {
			if at := slices.IndexFunc(rules.Entry.Fields, func(f config.Setting) bool { return f.Key == field }); at >= 0 {
				listed, _ := rules.Entry.Fields[at].Listed(text)
				return entries(listed)
			}
		}
	}
	return entries(value)
}

// Items of a list as a setting holds it: a list of the file, whose numbers are ids written without quotes, or the text of an environment
// variable, a list written as JSON or items with commas or line ends between them
func entries(value any) []string {
	var out []string
	add := func(item string) {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	switch held := value.(type) {
	case nil:
	case []string:
		for _, item := range held {
			add(item)
		}
	case []any:
		for _, item := range held {
			add(plain(item))
		}
	case string:
		var listed []any
		if text := strings.TrimSpace(held); strings.HasPrefix(text, "[") && json.Unmarshal([]byte(text), &listed) == nil {
			return entries(listed)
		}
		for _, item := range strings.FieldsFunc(held, func(r rune) bool { return r == ',' || r == '\n' || r == '\r' }) {
			add(item)
		}
	default:
		add(plain(held))
	}
	return out
}

// An id as text, a number written without the exponent a large one would be printed with
func plain(value any) string {
	switch held := value.(type) {
	case string:
		return held
	case float64:
		if held == float64(int64(held)) {
			return fmt.Sprint(int64(held))
		}
	case nil:
		return ""
	}
	return fmt.Sprint(value)
}

// Whether a toggle is on, as the file holds one or a variable words one
func on(value any) bool {
	switch held := value.(type) {
	case bool:
		return held
	case string:
		switch strings.ToLower(strings.TrimSpace(held)) {
		case "1", "on", "true", "yes", "y", "enable", "enabled":
			return true
		}
		return false
	}
	return config.Truthy(value)
}

// Whether the text holds one of the patterns that count as naming the bot, each matched in any case. A pattern that is no pattern is
// told once in the log and matches nothing
func (a *Access) worded(patterns []string, text string) bool {
	if len(patterns) == 0 || strings.TrimSpace(text) == "" {
		return false
	}
	source := strings.Join(patterns, "\x00")
	a.mu.Lock()
	compiled, ok := a.words[source]
	if !ok {
		for _, pattern := range patterns {
			expression, err := regexp.Compile("(?i)" + pattern)
			if err != nil {
				log.Warn().Str("pattern", pattern).Err(err).Msg("A pattern that counts as naming the bot can't be read and matches nothing")
				continue
			}
			compiled = append(compiled, expression)
		}
		// The lists of every profile and app are few, so one that changed leaves its old patterns behind only until there are many
		if len(a.words) >= 256 {
			clear(a.words)
		}
		a.words[source] = compiled
	}
	a.mu.Unlock()
	for _, expression := range compiled {
		if expression.MatchString(text) {
			return true
		}
	}
	return false
}
