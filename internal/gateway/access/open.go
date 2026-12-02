package access

import (
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Where a chat app of a profile lets in whoever writes, with no list naming them, no approval and no pairing code
type Opening struct {
	// Name of the app, empty for what opens every app of the profile, and what a person calls it
	App, Title string
	// Where whoever writes is let in, as words that follow "let in": "on every chat app", "in direct chats", "in the chat 12345"
	Where string
	// It lets in other bots rather than people
	Bots bool
	// It lets in strangers who write directly rather than those who write in a chat of several people, who were let into that chat
	Direct bool
	// Everyone let in there may run every command, none being kept to the people the settings name
	Commands bool
	// Key of the setting that lets them in, and the value that shuts them out again with nothing else changed
	Key    string
	Closed any
}

// Every place a chat app of the profile that is on lets in whoever writes, as the engine weighs a message: what opens every app, then for
// each app what opens it, its direct chats, its chats of several people, the chats it names open or whose rules open them, and other bots
// answered whatever they write. An app whose people are let in by the app itself is left out
func (a *Access) Open(cfg *config.Config) []Opening {
	var out []Opening
	apps := slices.DeleteFunc(a.Apps(cfg), func(app App) bool { return !app.On || app.Shape.Trusted })
	if len(apps) == 0 {
		return nil
	}
	commands := func(p policy, several bool) bool {
		limited, _, _ := p.commands(nil, several)
		return !limited
	}
	of := func(app App) policy {
		return policy{cfg: cfg, app: app.Name, view: cfg.View(gatewayconfig.Platform(app.Name))}
	}
	everywhere := slices.ContainsFunc(apps, func(app App) bool { return commands(of(app), false) })
	if on(cfg.Get(accessconfig.AllowAll)) {
		out = append(out, Opening{Where: "on every chat app", Direct: true, Commands: everywhere, Key: accessconfig.AllowAll, Closed: false})
	}
	if shared := entries(cfg.Get(accessconfig.AllowedUsers)); slices.Contains(shared, "*") {
		out = append(out, Opening{Where: "on every chat app", Direct: true, Commands: everywhere, Key: accessconfig.AllowedUsers,
			Closed: without(shared, "*")})
	}
	for _, app := range apps {
		section := gatewayconfig.Platform(app.Name)
		p := of(app)
		opening := func(where string, direct bool, name string, closed any) Opening {
			return Opening{App: app.Name, Title: app.Title, Where: where, Direct: direct, Commands: commands(p, !direct),
				Key: accessconfig.Of(section, name), Closed: closed}
		}
		if p.on(accessconfig.AllowEveryone) {
			out = append(out, opening("on "+app.Title, true, accessconfig.AllowEveryone, false))
		}
		if from := p.list(accessconfig.AllowFrom); slices.Contains(from, "*") {
			out = append(out, opening("on "+app.Title, true, accessconfig.AllowFrom, without(from, "*")))
		}
		if p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Open {
			out = append(out, opening("in direct chats on "+app.Title, true, accessconfig.DirectPolicy, accessconfig.Pairing))
		}
		if !app.Shape.Groups {
			continue
		}
		if p.choice(accessconfig.GroupPolicy, accessconfig.Allowlist) == accessconfig.Open {
			out = append(out, opening("in every chat of several people on "+app.Title, false, accessconfig.GroupPolicy, accessconfig.Allowlist))
		}
		if from := p.list(accessconfig.GroupAllowFrom); slices.Contains(from, "*") {
			out = append(out, opening("in every chat of several people on "+app.Title, false, accessconfig.GroupAllowFrom, without(from, "*")))
		}
		if chats := p.list(accessconfig.OpenChats); len(chats) > 0 {
			out = append(out, opening("in the chats "+strings.Join(chats, ", ")+" on "+app.Title, false, accessconfig.OpenChats, []string{}))
		}
		rules, _ := p.view.Get(accessconfig.ChatRules).(map[string]any)
		for _, chat := range slices.Sorted(maps.Keys(rules)) {
			rule, _ := rules[chat].(map[string]any)
			if strings.ToLower(strings.TrimSpace(cast.ToString(rule[accessconfig.RulePolicy]))) != accessconfig.Open {
				continue
			}
			where := "in the chat " + chat + " on " + app.Title
			if strings.TrimSpace(chat) == "*" {
				where = "in every chat of several people on " + app.Title + ", by the rule of every chat"
			}
			opened := opening(where, false, accessconfig.ChatRules, nil)
			opened.Key, opened.Closed = accessconfig.Of(section, accessconfig.ChatRules)+"."+chat+"."+accessconfig.RulePolicy, accessconfig.Allowlist
			out = append(out, opened)
		}
		if app.Shape.Bots && p.choice(accessconfig.AllowBots, accessconfig.BotsNone) == accessconfig.BotsAll {
			bots := opening("on "+app.Title, false, accessconfig.AllowBots, accessconfig.BotsMentions)
			bots.Bots = true
			out = append(out, bots)
		}
	}
	return out
}

// The items of the list but the one given
func without(items []string, item string) []string {
	return slices.DeleteFunc(slices.Clone(items), func(each string) bool { return each == item })
}
