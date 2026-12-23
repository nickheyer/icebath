package server

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/models"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/fast"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// speeding manages per-session fast-tier window state and expiration timers.
type speeding struct {
	window fast.Window
	mu     sync.Mutex
	closes *time.Timer
}

// Speed source labels reported in ChatResponse.
const (
	speedSubagent = "subagent"
	speedRun      = "run"
	speedChat     = "chat"
	speedProfile  = "profile"
)

// speedFields returns API request fields for tier, or nil for normal speed or unsupported/refused models.
func speedFields(tier string, facts provider.Facts, mode provider.APIMode) map[string]any {
	if tier == "" {
		return nil
	}
	return provider.TierFields(facts, mode, tier)
}

// withSpeed replaces existing tier fields in extra with speed.
func withSpeed(facts provider.Facts, extra, speed map[string]any) map[string]any {
	out := facts.WithoutTier(extra)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, speed)
	return out
}

// speedTier returns the configured service tier, or empty if normal or invalid.
func speedTier(settings *config.Config) string {
	tier, err := provider.Tier(settings.GetString(agentconfig.ServiceTier))
	if err != nil || !provider.StaticTier(tier) && !provider.BoundedTier(tier) {
		return ""
	}
	return tier
}

// windowed maps bounded tiers ("auto", "cold") to "priority" when active.
func windowed(tier string) string {
	if provider.BoundedTier(tier) {
		return "priority"
	}
	return tier
}

// speeder returns the root run controlling fast-tier window state (the root parent for subagents).
func (r *run) speeder() *run {
	if c := r.subagent(); c != nil {
		if root := c.root(); root != nil {
			return root
		}
	}
	return r
}

// asking returns the service tier to request for the next call based on settings and fast-window state.
func (a *Agent) asking(r *run, settings *config.Config) string {
	now, at := time.Now(), r.speeder()
	tier := speedTier(settings)
	if provider.BoundedTier(tier) {
		tier = ""
		if at.speed.window.Open(now) {
			tier = "priority"
		}
	}
	// Only send "flex" when explicitly chosen for the session, run, or subagent, never from profile defaults.
	if tier == "flex" && a.speedFrom(r) == speedProfile {
		tier = ""
	}
	return tier
}

// requestFields merges native compaction, subagent route overrides, and speed tier fields into request extras.
func (a *Agent) requestFields(r *run, settings *config.Config, route provider.Route, engine contexts.Engine) map[string]any {
	facts := a.facts(a.ctx, settings, route)
	extra := a.nativeFields(r, settings, route, engine)
	if c := r.subagent(); c != nil && c.place != nil {
		if len(c.place.extra) > 0 {
			extra = maps.Clone(extra)
			if extra == nil {
				extra = map[string]any{}
			}
			maps.Copy(extra, c.place.extra)
		}
		if c.place.tiered {
			return extra
		}
	}
	if fields := speedFields(a.asking(r, settings), facts, route.Mode); len(fields) > 0 {
		return withSpeed(facts, extra, fields)
	}
	return extra
}

// beginFast opens and schedules the fast-tier window when a top-level turn starts.
func (a *Agent) beginFast(ctx context.Context, r *run, settings *config.Config, watched bool) {
	if r.subagent() != nil {
		return
	}
	tier := speedTier(settings)
	first := tier == provider.SpeedCold && watched && a.firstReply(ctx, r)
	opened := r.speed.window.Begin(tier, first, watched, settings.GetDuration(agentconfig.FastWindow), time.Now())
	a.timeFast(r)
	if opened {
		a.changed(r)
	}
}

// firstReply reports whether the session has no prior model/tool messages and at most one user message.
func (a *Agent) firstReply(ctx context.Context, r *run) bool {
	store, err := a.store()
	if err != nil {
		return false
	}
	history, err := store.Messages(ctx, r.sessionID(), sessions.Model)
	if err != nil {
		return false
	}
	said := 0
	for _, m := range history {
		switch m.GetRole() {
		case sessionsv1.Role_ROLE_ASSISTANT, sessionsv1.Role_ROLE_TOOL:
			return false
		case sessionsv1.Role_ROLE_USER:
			if m.GetDisplay() != "hidden" {
				said++
			}
		}
	}
	return said <= 1
}

// present refreshes the active fast-tier window on user interaction without taking r.mu.
func (a *Agent) present(r *run) {
	if r.speed.window.Extend(time.Now()) {
		a.timeFast(r)
		go a.changedSpared(r)
	}
}

// timeFast schedules a watcher update when the active fast-tier window expires.
func (a *Agent) timeFast(r *run) {
	until := r.speed.window.Until(time.Now())
	r.speed.mu.Lock()
	defer r.speed.mu.Unlock()
	if r.speed.closes != nil {
		r.speed.closes.Stop()
		r.speed.closes = nil
	}
	if until.IsZero() {
		return
	}
	r.speed.closes = time.AfterFunc(time.Until(until), func() { a.changedSpared(r) })
}

// tierServed maps a provider usage tier string to the /fast speed name.
func tierServed(tier string) string {
	switch tier {
	case "fast", "priority":
		return provider.SpeedFast
	case "ultrafast":
		return provider.SpeedUltrafast
	case "flex":
		return provider.SpeedSlow
	}
	return ""
}

// served records tier-refusal cooldowns and notifies speed telemetry listeners.
func (a *Agent) served(r *run, route provider.Route, request *provider.Request, response *provider.Response) {
	settings := a.settings(r)
	facts := a.facts(a.ctx, settings, route)
	asked := facts.AskedTier(request.Extra)
	if asked == "" {
		return
	}
	outcome := SpeedStandard
	switch tier := response.Usage; {
	case response.Refused != "":
		outcome = SpeedRefused
		if _, held := facts.Remedy(provider.TierRefusal(asked)); held {
			break
		}
		until := time.Now().Add(provider.FastAgain)
		a.learn(settings, route, func(learned *provider.Facts) { learned.Refuse(provider.TierRefusal(asked), provider.Until(until)) })
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("Provider refused faster tier for this account, so the normal tier is used until %s", until.Format(time.TimeOnly))
		go a.changedSpared(r)
	case tier != nil && tier.Tier != "" && tier.Tier != "default" && tier.Tier != "standard":
		outcome = SpeedServed
	}
	a.hearing.mu.Lock()
	tell := a.hearing.sped
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Sped{Profile: r.profileName(), Tier: provider.TierWord(asked), Outcome: outcome})
	}
}

// speedOf returns the human-readable speed name and active service tier for r.
func (a *Agent) speedOf(r *run) (string, string) {
	settings := a.settings(r)
	_, route, err := a.currentBy(r, a.viewing(r))
	return a.speedOn(a.ctx, settings, route, err)
}

// speedOn resolves the speed name and active service tier for settings and route.
func (a *Agent) speedOn(ctx context.Context, settings *config.Config, route provider.Route, err error) (string, string) {
	tier := speedTier(settings)
	asked := windowed(tier)
	if err != nil || len(speedFields(asked, a.facts(ctx, settings, route), route.Mode)) == 0 {
		return provider.TierWord(tier), ""
	}
	return provider.TierWord(tier), asked
}

// speedFrom determines whether the session's speed originates from a subagent, run, chat, or profile.
func (a *Agent) speedFrom(r *run) string {
	if c := r.subagent(); c != nil && c.place != nil && c.place.tiered {
		return speedSubagent
	}
	r.mu.Lock()
	w := r.wants
	r.mu.Unlock()
	if w != nil {
		if _, asked := w.settings[agentconfig.ServiceTier]; asked {
			return speedRun
		}
	}
	if _, held := r.own()[agentconfig.ServiceTier]; held {
		return speedChat
	}
	return speedProfile
}

// speedShown returns the active status-line speed word and window expiration using cached local model facts.
func (a *Agent) speedShown(r *run) (string, time.Time) {
	settings := a.settings(r)
	_, route, err := a.currentBy(r, a.viewing(r))
	word, tier := a.speedOn(models.Offline(a.ctx), settings, route, err)
	now, at := time.Now(), r.speeder()
	if tier == "" {
		return "", time.Time{}
	}
	until := at.speed.window.Until(now)
	if word == provider.SpeedCold && until.IsZero() {
		return "", time.Time{}
	}
	return word, until
}

// Slowed describes a model with a temporarily suppressed faster tier for an account.
type Slowed struct {
	Provider, Account, Model string
	Until                    time.Time
}

// fasterTiers lists service tiers tracked for temporary refusal cooldowns.
var fasterTiers = []string{"priority", "ultrafast"}

// Slowed returns models in profile with a faster tier currently in refusal cooldown.
func (a *Agent) Slowed(profile string) []Slowed {
	settings := a.config.In(profile)
	routes := map[string]provider.Route{}
	if _, route, err := a.routeModelBy(settings, "", settings.GetString(agentconfig.Provider), settings.GetString(agentconfig.Model),
		a.looking()); err == nil && route.Model != "" {
		routes[routeKey(route)+"\x00"+route.Account] = route
	}
	a.mu.Lock()
	runs := slices.Collect(maps.Values(a.runs))
	a.mu.Unlock()
	for _, r := range runs {
		if r.profileName() != profile {
			continue
		}
		if _, route, err := a.currentBy(r, a.viewing(r)); err == nil && route.Model != "" {
			routes[routeKey(route)+"\x00"+route.Account] = route
		}
	}
	var out []Slowed
	for _, route := range routes {
		facts := a.facts(a.ctx, settings, route)
		for _, tier := range fasterTiers {
			remedy, held := facts.Remedy(provider.TierRefusal(tier))
			if !held || remedy.Kind != provider.RemedyUntil {
				continue
			}
			slowed := Slowed{Provider: route.Provider, Model: route.Model, Until: remedy.At}
			if instance, ok := a.provider(settings, route.Provider); ok {
				slowed.Provider = instance.Label()
				if route.Account != "" {
					slowed.Account = instance.AccountTitle(route.Account)
				}
			}
			out = append(out, slowed)
			break
		}
	}
	slices.SortFunc(out, func(x, y Slowed) int {
		return cmp.Or(strings.Compare(x.Provider, y.Provider), strings.Compare(x.Account, y.Account), strings.Compare(x.Model, y.Model))
	})
	return out
}

// speedState returns the status-line speed word and expiration timestamp for session updates.
func (a *Agent) speedState(r *run) (string, *timestamppb.Timestamp) {
	speed, until := a.speedShown(r)
	if until.IsZero() {
		return speed, nil
	}
	return speed, timestamppb.New(until)
}

// SpeedNow formats the current speed configuration and window status for /fast.
func (a *Agent) SpeedNow(id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	// Resolve the route once for both speed calculation and model details.
	settings := a.settings(r)
	_, route, routeErr := a.currentBy(r, a.viewing(r))
	facts := a.facts(a.ctx, settings, route)
	speed, tier := a.speedOn(a.ctx, settings, route, routeErr)
	window := settings.GetDuration(agentconfig.FastWindow)
	length := strs.Span(window)
	now, at := time.Now(), r.speeder()
	var text string
	switch {
	case provider.BoundedTier(speed) && window <= 0:
		text = "Speed is " + provider.SpeedTitle(speed) + " in this session, but Fast window is zero, so requests go at normal speed. " +
			"/settings fast window gives it a length."
	case speed == provider.SpeedAuto:
		text = "This session runs at automatic speed: fast for " + length + " after each message you send, then normal."
	case speed == provider.SpeedCold:
		text = "This session only runs fast on its first reply, for " + length + ", then normal."
	default:
		text = "This session runs at " + speed + " speed."
	}
	switch from := a.speedFrom(r); {
	case from == speedSubagent:
		text += " The subagent's task or the subagent Speed setting requested it."
	case from == speedProfile && speed != provider.SpeedNormal:
		text += " New sessions run at it too."
	}
	refused, held := facts.Remedy(provider.TierRefusal(windowed(speedTier(settings))))
	switch {
	case routeErr != nil:
	case speed != provider.SpeedNormal && held && refused.Kind == provider.RemedyUntil:
		text += fmt.Sprintf(" %s refused the faster tier of %s for your account, so requests go at normal speed until %s, when it is asked "+
			"again.", cmp.Or(a.providerTitle(settings, route.Provider), "The provider"), route.Model, refused.At.Local().Format("15:04"))
	case speed != provider.SpeedNormal && tier == "":
		text += " Its model " + route.Model + " does not have a faster tier, so requests go at normal speed."
	case speed == provider.SpeedNormal && slices.Contains(facts.Tiers(), "priority") && !facts.TierRefused(route.Mode, "priority"):
		text += " Its model has fast mode: /fast fast turns it on for every request, /fast auto for a while after each message."
	}
	if until := at.speed.window.Until(now); tier != "" && !until.IsZero() {
		text += " Requests go fast for " + strs.Span(until.Sub(now).Round(time.Second)) + " more."
	} else if tier != "" && speed == provider.SpeedAuto {
		text += " Requests go at normal speed until your next message."
	}
	return text, nil
}

// offers reports whether the session's current model supports speed.
func (a *Agent) offers(r *run, speed string) bool {
	tier, err := provider.Tier(speed)
	if err != nil {
		return false
	}
	settings := a.settings(r)
	_, route, err := a.currentBy(r, a.viewing(r))
	return err == nil && len(speedFields(windowed(tier), a.facts(a.ctx, settings, route), route.Mode)) > 0
}

// respeed closes the fast window if settings no longer use a bounded speed tier.
func (a *Agent) respeed(r *run) {
	if !provider.BoundedTier(speedTier(a.settings(r))) {
		r.speed.window.Close()
		a.timeFast(r)
	}
}

// ToggleSpeed toggles between fast and normal speed for the session or (if global) the profile.
func (a *Agent) ToggleSpeed(ctx context.Context, id string, global bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	settings, set := a.ownSettings(r), a.SetSpeed
	if global {
		settings, set = a.config.In(r.profileName()), a.SetProfileSpeed
	}
	next := provider.SpeedFast
	if provider.StaticTier(speedTier(settings)) {
		next = provider.SpeedNormal
	}
	return set(ctx, id, next, false)
}

// SetProfileSpeed updates the profile's default speed for new sessions.
func (a *Agent) SetProfileSpeed(ctx context.Context, id, speed string, clear bool) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	value := provider.SpeedNormal
	if !clear {
		if value, err = speedValue(speed); err != nil {
			return "", err
		}
	}
	if err := a.profileWrites(r); err != nil {
		return "", err
	}
	if err := a.config.In(r.profileName()).Set(agentconfig.ServiceTier, value); err != nil {
		return "", err
	}
	// The session takes the speed it set for the profile, as /fast <speed> --global does.
	if err := a.keepOwn(ctx, r, map[string]any{agentconfig.ServiceTier: nil}); err != nil {
		return "", err
	}
	a.respeed(r)
	a.changed(r)
	return "Speed is now " + provider.SpeedTitle(value) + " in this session and in new sessions for the profile.", nil
}
