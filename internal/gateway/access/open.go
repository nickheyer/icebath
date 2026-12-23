package access

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Opening describes a place where an enabled chat app accepts messages without an allowlist, approval, or pairing code.
type Opening struct {
	// App is the app key (empty when the setting applies to all apps in the profile), and Title is its display name.
	App, Title string
	// Where describes the open scope for display, such as "on every chat app" or "in direct chats".
	Where string
	// Bots is true when the opening admits other bots rather than human users.
	Bots bool
	// Direct is true when the opening admits unknown direct-message senders rather than group chat participants.
	Direct bool
	// Commands is true when admitted senders can run all commands without restriction.
	Commands bool
	// Key is the config setting key for this opening, and Closed is the value that restricts it again.
	Key    string
	Closed any
	// True when DirectPolicy or GroupPolicy is Open without an explicit allow-all opt-in
	Unconfirmed bool
}

// RefusesStart returns an error when an enabled chat app sets DirectPolicy or GroupPolicy to Open without either profile-wide
// AllowAll or per-app AllowEveryone enabled. Trusted apps enforce their own access control and are never refused.
func (a *Access) RefusesStart(cfg *config.Config, name, title string, shape Shape) error {
	if shape.Trusted {
		return nil
	}
	app := normal(name)
	if app == "" || !config.Named(app) {
		return nil
	}
	p := policy{cfg: cfg, app: app, view: cfg.View(gatewayconfig.Platform(app))}
	directOpen := p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Open
	groupOpen := shape.Groups && p.choice(accessconfig.GroupPolicy, accessconfig.Allowlist) == accessconfig.Open
	if !directOpen && !groupOpen {
		return nil
	}
	if on(cfg.Get(accessconfig.AllowAll)) || p.on(accessconfig.AllowEveryone) {
		return nil
	}
	shown := cmp.Or(strings.TrimSpace(title), strs.Capital(app))
	what := "Direct chats is set to Anyone"
	switch {
	case directOpen && groupOpen:
		what = "Direct chats and Group chats are set to Anyone"
	case groupOpen:
		what = "Group chats is set to Anyone"
	}
	section := gatewayconfig.Platform(app)
	return fmt.Errorf("Refusing to start %s because %s without Allow everyone turned on. Turn on /settings %s to confirm open access, "+
		"or restrict access to allowed users with /settings %s.", shown, what, accessconfig.Of(section, accessconfig.AllowEveryone), section)
}

// Open lists every open entry point on enabled chat apps in the profile, ordered by scope: profile-wide, per-app,
// direct chats, group chats, specific chats or chat rules, and bot-to-bot replies.
// Apps that enforce their own access control are excluded.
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
		confirmed := on(cfg.Get(accessconfig.AllowAll)) || p.on(accessconfig.AllowEveryone)
		if p.on(accessconfig.AllowEveryone) {
			out = append(out, opening("on "+app.Title, true, accessconfig.AllowEveryone, false))
		}
		if from := p.list(accessconfig.AllowFrom); slices.Contains(from, "*") {
			out = append(out, opening("on "+app.Title, true, accessconfig.AllowFrom, without(from, "*")))
		}
		if p.choice(accessconfig.DirectPolicy, accessconfig.Auto) == accessconfig.Open {
			opened := opening("in direct chats on "+app.Title, true, accessconfig.DirectPolicy, accessconfig.Pairing)
			opened.Unconfirmed = !confirmed
			out = append(out, opened)
		}
		if !app.Shape.Groups {
			continue
		}
		if p.choice(accessconfig.GroupPolicy, accessconfig.Allowlist) == accessconfig.Open {
			opened := opening("in every group chat on "+app.Title, false, accessconfig.GroupPolicy, accessconfig.Allowlist)
			opened.Unconfirmed = !confirmed
			out = append(out, opened)
		}
		if from := p.list(accessconfig.GroupAllowFrom); slices.Contains(from, "*") {
			out = append(out, opening("in every group chat on "+app.Title, false, accessconfig.GroupAllowFrom, without(from, "*")))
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
				where = "in all group chats on " + app.Title + " via wildcard rule"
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

// without returns list with the given item removed.
func without(items []string, item string) []string {
	return slices.DeleteFunc(slices.Clone(items), func(each string) bool { return each == item })
}
