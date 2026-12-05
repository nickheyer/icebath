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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/fast"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The speed of a session that changes as it runs: the window of automatic and first reply speed with the timer that tells the windows
// once it closes. A provider refusing the faster tier is kept with the account's status, where every session on the account sees it
type speeding struct {
	window fast.Window
	mu     sync.Mutex
	closes *time.Timer
}

// Where the speed of a session comes from, as ChatResponse names it: a subagent's own route, what a run asks of its reply, the session's
// own, the profile's Speed
const (
	speedSubagent = "subagent"
	speedRun      = "run"
	speedChat     = "chat"
	speedProfile  = "profile"
)

// Request fields that ask a model on its provider for the speed tier, nil at normal speed or where the model there has no such tier
func speedFields(tier, model, kind, base string) map[string]any {
	if tier == "" {
		return nil
	}
	return provider.TierFields(model, kind, base, tier)
}

// The request fields with those of a speed tier over them, any speed field they held let go of
func withSpeed(extra, speed map[string]any) map[string]any {
	out := provider.WithoutTier(extra)
	if out == nil {
		out = map[string]any{}
	}
	maps.Copy(out, speed)
	return out
}

// Tier the speed setting of the settings names: priority or ultrafast, asked with every request, or auto or cold, the fast one asked for a
// while. Empty at normal speed or for a word that names no tier
func speedTier(settings *config.Config) string {
	tier, err := provider.Tier(settings.GetString(agentconfig.ServiceTier))
	if err != nil || !provider.StaticTier(tier) && !provider.BoundedTier(tier) {
		return ""
	}
	return tier
}

// Tier a request of the speed asks for: the speed's own, the fast one for automatic and first reply speed while their window is open
func windowed(tier string) string {
	if provider.BoundedTier(tier) {
		return "priority"
	}
	return tier
}

// The run whose speed the session's requests take: the session's own, for a subagent the session at the root of its tree, whose reply the
// person waits on
func (r *run) speeder() *run {
	if c := r.subagent(); c != nil {
		if root := c.root(); root != nil {
			return root
		}
	}
	return r
}

// Tier the session's next request on the route asks for: the speed's own with every request, the fast one while the window of automatic or
// first reply speed is open. None for a model whose provider refused the faster tier for the route's account, until it is asked again
func (a *Agent) asking(r *run, settings *config.Config, instance provider.Instance, route provider.Route) string {
	now, at := time.Now(), r.speeder()
	tier := speedTier(settings)
	if provider.BoundedTier(tier) {
		tier = ""
		if at.speed.window.Open(now) {
			tier = "priority"
		}
	}
	// The slow tier answers a person only where they chose it for the session, or where a run or a subagent's task asks it for its own work:
	// never from the profile's Speed alone
	if tier == "flex" && a.speedFrom(r) == speedProfile {
		tier = ""
	}
	if tier != "" && !a.credentials.Slowed(instance, route.Account, route.Model).IsZero() {
		return ""
	}
	return tier
}

// Fields the session's requests carry past the usual ones: what the route's native compaction takes, those a subagent's route sets, and
// those of the speed the session runs at now, a speed the subagent's route asked for over the session's setting
func (a *Agent) requestFields(r *run, settings *config.Config, instance provider.Instance, route provider.Route, engine contexts.Engine) map[string]any {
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
	if fields := speedFields(a.asking(r, settings, instance, route), route.Model, instance.Spec.Name, route.BaseURL); len(fields) > 0 {
		return withSpeed(extra, fields)
	}
	return extra
}

// A reply starts: the window of automatic and first reply speed closes, then opens for Fast window where a user waits on the reply, for
// first reply speed on the session's first reply alone. A subagent has none of its own, riding the window of its root. The windows of the
// session are told of a window that opened, and again once it closes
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

// Whether the session's transcript holds nothing of the model or a tool, and of the user nothing but the message the reply answers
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

// heard is called when the user steered the reply or answered its question, so they are at the keyboard: the fast window that the reply
// opened runs its full length again, and the windows are notified. It does not take the run's lock, so callers can hold that lock.
func (a *Agent) heard(r *run) {
	if r.speed.window.Extend(time.Now()) {
		a.timeFast(r)
		go a.changed(r)
	}
}

// Arms the timer that tells the windows of the session once its fast window closes, none while it is closed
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
	r.speed.closes = time.AfterFunc(time.Until(until), func() { a.changed(r) })
}

// Faster tier that served a call in the words /fast takes, fast or ultrafast. Empty for the usual one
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

// What a request asked of the tiers, by the tier's name: priority for Priority Processing, fast mode and a fast deployment, ultrafast,
// flex. Empty for none
func askedTier(extra map[string]any) string {
	return provider.AskedTier(extra)
}

// A request that asked for a faster tier came back: one the provider refused for the model on the account is left out of the session's
// requests until it is asked again, the transport having told the user. What hears of it is told how each such request was served
func (a *Agent) served(r *run, route provider.Route, request *provider.Request, response *provider.Response) {
	asked := askedTier(request.Extra)
	if asked == "" {
		return
	}
	outcome := SpeedStandard
	switch tier := response.Usage; {
	case response.Refused != "":
		outcome = SpeedRefused
		instance, ok := a.provider(a.settings(r), route.Provider)
		if !ok || !a.credentials.Slowed(instance, route.Account, route.Model).IsZero() {
			break
		}
		until := time.Now().Add(provider.FastAgain)
		if err := a.credentials.Slow(instance, route.Account, route.Model, until); err != nil {
			log.Warn().Str("session", r.sessionID()).Err(err).Msg("The refused faster tier could not be kept with the account")
			break
		}
		log.Warn().Str("session", r.sessionID()).Str("model", route.Model).
			Msgf("The provider refused the faster tier for this account, using the normal tier until %s", until.Format(time.TimeOnly))
		go a.changed(r)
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

// The speed the session asks its model for in words, and the service tier its requests carry for it, empty at normal speed or where its
// model has no faster tier
func (a *Agent) speedOf(r *run) (string, string) {
	settings := a.settings(r)
	instance, route, err := a.currentBy(r, a.viewing(r))
	return speedOn(settings, instance, route, err)
}

// The speed the settings ask the model for in words: normal, fast, ultrafast, auto or cold. And the service tier requests on the route
// carry for it, the fast one for auto and cold, empty at normal speed, where the route's model has no faster tier, or for a route that
// could not be worked out
func speedOn(settings *config.Config, instance provider.Instance, route provider.Route, err error) (string, string) {
	tier := speedTier(settings)
	asked := windowed(tier)
	if err != nil || len(speedFields(asked, route.Model, instance.Spec.Name, route.BaseURL)) == 0 {
		return provider.TierWord(tier), ""
	}
	return provider.TierWord(tier), asked
}

// Where the speed of the session comes from: a subagent's own route, what a run asks of the reply running, the session's own, the profile's
// Speed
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

// What the status line of the session says of its speed: the speed its requests ask for, nothing at normal speed, where the model has
// no faster tier or its provider refused it for the account. And when the window of automatic and first reply speed closes, zero while it
// is closed. First reply speed says nothing once its window closed for good
func (a *Agent) speedShown(r *run) (string, time.Time) {
	settings := a.settings(r)
	instance, route, err := a.currentBy(r, a.viewing(r))
	word, tier := speedOn(settings, instance, route, err)
	now, at := time.Now(), r.speeder()
	if tier == "" || !a.credentials.Slowed(instance, route.Account, route.Model).IsZero() {
		return "", time.Time{}
	}
	until := at.speed.window.Until(now)
	if word == provider.SpeedCold && until.IsZero() {
		return "", time.Time{}
	}
	return word, until
}

// A model whose provider refused the faster tier for one of its accounts, left out of the requests on that account until Until: the
// provider and the account by the names a user knows them by, the account empty for the credential outside the accounts
type Slowed struct {
	Provider, Account, Model string
	Until                    time.Time
}

// Models whose provider refused the faster tier for an account of the profile, by provider, account and model
func (a *Agent) Slowed(profile string) []Slowed {
	var out []Slowed
	for _, instance := range a.providers.Instances(a.config.In(profile)) {
		for account, models := range a.credentials.SlowedModels(instance) {
			shown := ""
			if account != "" {
				shown = instance.AccountTitle(account)
			}
			for model, until := range models {
				out = append(out, Slowed{Provider: instance.Label(), Account: shown, Model: model, Until: until})
			}
		}
	}
	slices.SortFunc(out, func(x, y Slowed) int {
		return cmp.Or(strings.Compare(x.Provider, y.Provider), strings.Compare(x.Account, y.Account), strings.Compare(x.Model, y.Model))
	})
	return out
}

// The speed the state of the session tells its windows, and when its window closes, nil while it is closed
func (a *Agent) speedState(r *run) (string, *timestamppb.Timestamp) {
	speed, until := a.speedShown(r)
	if until.IsZero() {
		return speed, nil
	}
	return speed, timestamppb.New(until)
}

// The speed the session runs at and whether its model has it, as /fast alone says: for automatic and first reply speed how long the window
// lasts and whether it is open now. A model whose provider refused the faster tier for the account, until when. Where the speed comes from
func (a *Agent) SpeedNow(id string) (string, error) {
	r, err := a.run(id)
	if err != nil {
		return "", err
	}
	// The route is worked out once, for the speed and for what the note says of its model
	settings := a.settings(r)
	instance, route, routeErr := a.currentBy(r, a.viewing(r))
	speed, tier := speedOn(settings, instance, route, routeErr)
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
	switch {
	case routeErr != nil:
	case speed != provider.SpeedNormal && tier == "":
		text += " Its model " + route.Model + " does not have a faster tier, so requests go at normal speed."
	case speed == provider.SpeedNormal && offersOn(instance, route, provider.SpeedFast):
		text += " Its model has fast mode: /fast fast turns it on for every request, /fast auto for a while after each message."
	}
	if until := a.credentials.Slowed(instance, route.Account, route.Model); tier != "" && !until.IsZero() {
		text += fmt.Sprintf(" %s refused the faster tier of %s for your account, so requests go at normal speed until %s, when it is asked "+
			"again.", cmp.Or(a.providerTitle(settings, route.Provider), "The provider"), route.Model, until.Local().Format("15:04"))
	} else if until := at.speed.window.Until(now); tier != "" && !until.IsZero() {
		text += " Requests go fast for " + strs.Span(until.Sub(now).Round(time.Second)) + " more."
	} else if tier != "" && speed == provider.SpeedAuto {
		text += " Requests go at normal speed until your next message."
	}
	return text, nil
}

// Whether the session's model on its provider has the speed
func (a *Agent) offers(r *run, speed string) bool {
	if _, err := provider.Tier(speed); err != nil {
		return false
	}
	instance, route, err := a.currentBy(r, a.viewing(r))
	return err == nil && offersOn(instance, route, speed)
}

// Whether the route's model on its provider has the speed, the fast tier for automatic and first reply speed
func offersOn(instance provider.Instance, route provider.Route, speed string) bool {
	tier, err := provider.Tier(speed)
	return err == nil && len(speedFields(windowed(tier), route.Model, instance.Spec.Name, route.BaseURL)) > 0
}

// The session's speed changed: a window of automatic or first reply speed that no longer applies closes, the windows told
func (a *Agent) respeed(r *run) {
	if !provider.BoundedTier(speedTier(a.settings(r))) {
		r.speed.window.Close()
		a.timeFast(r)
	}
}

// Switches the session's speed, or with global the speed of new sessions of its profile, to fast, or back to normal from fast or ultrafast,
// as alpha's toggle does. The note the control gives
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

// Sets the speed of new sessions of the session's profile, as Speed keeps it. With clear new sessions run at normal speed again. The note
// the control gives, which says so when the session keeps its own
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
	if err := a.config.In(r.profileName()).Set(agentconfig.ServiceTier, value); err != nil {
		return "", err
	}
	a.respeed(r)
	a.changed(r)
	said := "Speed is now " + provider.SpeedTitle(value) + " in new sessions for the profile."
	if a.speedFrom(r) == speedChat {
		said += " This session keeps its own, " + provider.SpeedTitle(provider.TierWord(speedTier(a.ownSettings(r)))) +
			": /fast reset lets the profile's take over."
	}
	return said, nil
}
