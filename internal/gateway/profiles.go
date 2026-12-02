package gateway

import (
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// A rule that has chats of a profile's accounts answered by another profile: the app, chat, thread and person it is for, each empty for
// every one, and the profile that answers
type profileRoute struct {
	app, chat, thread, user, profile string
}

// The rules of the profile of the settings that name a profile to answer, in the order they are written
func profileRoutes(cfg *config.Config) []profileRoute {
	records, _ := cfg.Get(gatewayconfig.ProfileRoutes).([]any)
	var out []profileRoute
	for _, record := range records {
		fields, ok := record.(map[string]any)
		if !ok {
			continue
		}
		field := func(name string) string { return strings.TrimSpace(cast.ToString(fields[name])) }
		rule := profileRoute{app: strings.ToLower(field(gatewayconfig.RouteApp)), chat: field(gatewayconfig.RouteChat),
			thread: field(gatewayconfig.RouteThread), user: field(gatewayconfig.RouteUser), profile: field(gatewayconfig.RouteProfile)}
		if rule.profile != "" {
			out = append(out, rule)
		}
	}
	return out
}

// How much of the message the rule names, -1 when it names something the message is not: a rule that names more is more for the message
func (r profileRoute) fits(app string, message Message) int {
	score := 0
	for _, pair := range [][2]string{{r.app, app}, {r.chat, message.Chat.ID}, {r.thread, message.Chat.Thread}, {r.user, message.From.ID}} {
		switch {
		case pair[0] == "":
		case strings.EqualFold(pair[0], pair[1]):
			score++
		default:
			return -1
		}
	}
	return score
}

// The connection a message is handled through: the one it arrived on, or the connection the profile its rules name answers through it
// with. Of the rules that fit, the one that names the most of the message wins, the first written among equals
func (g *Gateway) routed(link *Link, message Message) *Link {
	best, target := -1, ""
	for _, rule := range profileRoutes(link.Config) {
		if score := rule.fits(link.Platform.Name, message); score > best {
			best, target = score, rule.profile
		}
	}
	if lent := g.lend(link, target); lent != nil {
		return lent
	}
	return link
}

// The connection the profile answers chats through the given one with: it writes through the same account, and keeps the chats, their
// sessions and its settings as the profile's own. Nil for no profile, the connection's own, one that is not there, and a connection that
// is itself lent
func (g *Gateway) lend(link *Link, profile string) *Link {
	if profile == "" || link.parent != nil || profile == link.Profile() {
		return nil
	}
	if !link.Config.Exists(profile) {
		log.Warn().Str("app", link.Platform.Name).Str("profile", link.Profile()).Str("names", profile).
			Msg("A rule has chats answered by a profile that is not there, so the profile of the account answers them")
		return nil
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if lent := link.lent[profile]; lent != nil {
		return lent
	}
	cfg := link.Config.In(profile)
	// A message put into one of its chats as if its person had sent it arrives on it, and waits its turn in its own lanes (errand.go)
	lent := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(link.Platform.Name)), Platform: link.Platform, host: link.host,
		ctx: link.ctx, cancel: func() {}, state: Connected, since: link.since, parent: link, lanes: map[string][]Message{}}
	if link.lent == nil {
		link.lent = map[string]*Link{}
	}
	link.lent[profile] = lent
	return lent
}

// The connections other profiles answer chats through the given one with, one for each profile its rules name for the app
func (g *Gateway) lends(link *Link) []*Link {
	var out []*Link
	for _, rule := range profileRoutes(link.Config) {
		if rule.app != "" && rule.app != link.Platform.Name {
			continue
		}
		if lent := g.lend(link, rule.profile); lent != nil && !slices.Contains(out, lent) {
			out = append(out, lent)
		}
	}
	return out
}
