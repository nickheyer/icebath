package gateway

import (
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// profileRoute routes messages from an account to another profile. Empty fields match any value.
type profileRoute struct {
	app, chat, thread, user, profile string
}

// profileRoutes returns the configured profile routing rules in declaration order.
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

// fits returns how many fields match the message, or -1 if any non-empty field differs.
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

// routed returns the link that handles message, preferring the most specific matching profile route (first on ties).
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

// lend returns a child link for profile that shares link's transport while using profile's settings and sessions.
// It returns nil if profile is empty, matches link's profile, does not exist, or link is already a child link.
func (g *Gateway) lend(link *Link, profile string) *Link {
	if profile == "" || link.parent != nil || profile == link.Profile() {
		return nil
	}
	if !link.Config.Exists(profile) {
		log.Warn().Str("app", link.Platform.Name).Str("profile", link.Profile()).Str("target", profile).
			Msg("Profile route targets a missing profile; using account profile")
		return nil
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if lent := link.lent[profile]; lent != nil {
		return lent
	}
	cfg := link.Config.In(profile)
	// Synthetic messages for this chat arrive on the child link and queue in its lanes (errand.go).
	lent := &Link{Config: cfg, Settings: cfg.View(gatewayconfig.Platform(link.Platform.Name)), Platform: link.Platform, host: link.host,
		ctx: link.ctx, cancel: func() {}, state: Connected, since: link.since, parent: link, lanes: map[string][]Message{}}
	if link.lent == nil {
		link.lent = map[string]*Link{}
	}
	link.lent[profile] = lent
	return lent
}

// lends returns all unique child links routed from link for link.Platform.Name.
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
