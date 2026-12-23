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

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// policy resolves access and chat rule settings for a chat app within a profile config.
type policy struct {
	cfg *config.Config
	// app is the normalized chat app name and view is its config section.
	app  string
	view config.View
}

// list returns trimmed items from an app list setting.
func (p policy) list(name string) []string {
	return entries(p.view.Get(name))
}

// on reports whether an app boolean setting is enabled.
func (p policy) on(name string) bool {
	return on(p.view.Get(name))
}

// choice returns a lowercase enum setting value, or fallback when empty.
func (p policy) choice(name, fallback string) string {
	if value := strings.ToLower(strings.TrimSpace(cast.ToString(p.view.Get(name)))); value != "" {
		return value
	}
	return fallback
}

// toggle returns an app boolean setting value, or fallback when unset.
func (p policy) toggle(name string, fallback bool) bool {
	if held := p.view.Get(name); held != nil {
		return on(held)
	}
	return fallback
}

// gate returns the per-chat policy for a group chat rule in lowercase, or empty for direct chats or unset rules.
func (p policy) gate(rule map[string]any, several bool) string {
	if !several {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cast.ToString(rule[accessconfig.RulePolicy])))
}

// approver reports whether any identity in who matches an "<app>:<id>" entry in the approvers list.
// Entries without an app prefix are ignored so IDs from one app cannot elevate permissions on another.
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

// rule merges applicable chat rules for chat and thread in specificity order: "*", chat ID, topic ID, then "<chat>:<topic>".
func (p policy) rule(chat names, thread string) map[string]any {
	rules, _ := p.view.Get(accessconfig.ChatRules).(map[string]any)
	return ruleIn(rules, chat, thread)
}

// ruleIn merges matching chat rule layers from least to most specific.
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

// said reports whether a chat rule field has a valid non-empty value.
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

// ChatRules defines per-chat overrides for agent instructions, skills, model, silence behavior, and writable directories.
type ChatRules struct {
	// Instructions appends chat-specific prompt guidance to each session.
	Instructions string
	// Skills lists extra skills to load for sessions in this chat.
	Skills []string
	// Provider and Model override the session defaults for this chat when non-empty.
	Provider, Model string
	// Silence controls whether the agent can skip replying: May, MayNot, or empty (group unmentioned default).
	Silence string
	// Writable lists directories beyond the session workspace that chat sessions can modify without approval.
	Writable []string
}

// Rules returns resolved chat rules for the given platform, chat, optional thread, and aliases.
func (a *Access) Rules(cfg *config.Config, platform, chat, thread string, aliases ...string) ChatRules {
	app := normal(platform)
	if app == "" || !config.Named(app) {
		return ChatRules{}
	}
	view := cfg.View(gatewayconfig.Platform(app))
	p := policy{cfg: cfg, app: app, view: view}
	rule := p.rule(places(chat, aliases...), thread)
	text := func(field string) string { return strings.TrimSpace(cast.ToString(rule[field])) }
	// Read stored ChatRules so non-absolute Writable paths pass through to tool path fencing.
	stored, _ := view.Stored(accessconfig.ChatRules).(map[string]any)
	rules := ChatRules{Instructions: text(accessconfig.RuleInstructions), Skills: entries(rule[accessconfig.RuleSkills]),
		Provider: text(accessconfig.RuleProvider), Model: text(accessconfig.RuleModel),
		Writable: p.written(accessconfig.RuleWritable, ruleIn(stored, places(chat, aliases...), thread)[accessconfig.RuleWritable])}
	if silence := strings.ToLower(text(accessconfig.RuleSilence)); silence == accessconfig.May || silence == accessconfig.MayNot {
		rules.Silence = silence
	}
	return rules
}

// needsMention reports whether a group message must mention the bot, checking chat rules, chat/topic overrides, and the app toggle.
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

// strangers resolves how unknown direct-message senders are handled: app override, profile override, DM policy, or automatic pairing.
// Under automatic policy, pairing codes are issued only while all allowlists are empty.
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

// written returns rule field entries, splitting string values according to the field's list delimiter rules.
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

// entries normalizes list config values, JSON arrays, or comma/newline-separated env var strings into trimmed items.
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

// plain formats numeric IDs without scientific notation and nil as empty string.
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

// on parses boolean values from config settings or environment variable strings.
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

// Spoken reports whether the chat app named app lets a group voice note that needs a mention be admitted by a mention word spoken in
// it: voice mentions are on and mention words are configured. Only then is the note sent to speech to text before admission.
func (a *Access) Spoken(cfg *config.Config, app string) bool {
	app = normal(app)
	if app == "" || !config.Named(app) {
		return false
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	return p.on(accessconfig.VoiceMentions) && len(p.list(accessconfig.MentionWords)) > 0
}

// Says reports whether text, transcribed from a voice note, names the bot through the mention words of the chat app named app.
func (a *Access) Says(cfg *config.Config, app, text string) bool {
	app = normal(app)
	if app == "" || !config.Named(app) {
		return false
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	return a.worded(p.list(accessconfig.MentionWords), text)
}

// worded reports whether text matches any configured case-insensitive mention regex, logging invalid patterns once on compilation.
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
				log.Warn().Str("pattern", pattern).Err(err).Msg("Invalid mention regex pattern ignored")
				continue
			}
			compiled = append(compiled, expression)
		}
		// Cap the compiled pattern cache to bound memory across config reloads.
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
