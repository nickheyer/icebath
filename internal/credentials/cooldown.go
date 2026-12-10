package credentials

import (
	"slices"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/provider"
)

// How long one model stays set aside on an account: a model its plan leaves out until its limits are reset by hand, and a model that
// reached a limit no longer than the longest window a provider resets on, a week, and a day more, so a reset stated months out never
// benches a model for months
const (
	entitlementBench = 365 * 24 * time.Hour
	windowCap        = 8 * 24 * time.Hour
	// Longest wait a request is retried through in place: a limit that lifts later than this moves to an idle account at once
	liveWait = time.Minute
)

// Plan windows that hold the whole account rather than one family of models, so a limit of one of them benches every model of the account
var AccountWindows = []string{"five_hour", "seven_day"}

// Error codes and words of a refusal that say the account's usage allowance is spent, so the first rate limit moves on at once
var (
	usageCodes = []string{"usage_limit_reached", "gousagelimit"}
	usageWords = []string{"usage limit reached", "usage limit has been reached"}
)

// A model one account may not use until a time, after a refusal with the HTTP status code, and the kind of its bench
type Cooldown struct {
	Until time.Time `json:"until"`
	Code  int       `json:"code,omitempty"`
	Kind  string    `json:"kind,omitempty"`
}

// The cooldown that keeps the model back on the account now. false when nothing keeps it back
func (s Status) cooling(model string) (Cooldown, bool) {
	cooldown, ok := s.Cooldowns[model]
	return cooldown, ok && time.Now().Before(cooldown.Until)
}

// When the model may be used with the account again, zero when nothing keeps it back. With no model named, the latest time any model is
// kept back by a limit: a plan that leaves one model out says nothing of the account, so it never holds back a caller that names none
func (s Status) Cooled(model string) time.Time {
	cooldown, _ := s.cooling(model)
	if model == "" {
		cooldown, _ = s.limited()
	}
	return cooldown.Until
}

// The cooldown of a limit that keeps a model back on the account now and lifts last, the models a plan leaves out left out. false when
// no limit keeps a model back
func (s Status) limited() (Cooldown, bool) {
	var latest Cooldown
	for name := range s.Cooldowns {
		if cooldown, ok := s.cooling(name); ok && cooldown.Kind != CooldownEntitlement && cooldown.Until.After(latest.Until) {
			latest = cooldown
		}
	}
	return latest, !latest.Until.IsZero()
}

// What a picker says of the limits of a provider's accounts
type Limits struct {
	// Every account the provider may take is benched as a whole until then, zero when not
	Account time.Time
	// Models no usable account can take until the time given, entitlement benches left out
	Models map[string]time.Time
}

// Limits returns what holds back the accounts the provider may take: when every one of them is benched as a whole, the time the first frees
// up, and otherwise each of the models given that every usable account sets aside for a limit, with the time the first account frees it.
// A model a plan leaves out is no limit that lifts, so it is left out. It reads what is kept and changes nothing
func (r *Registry) Limits(instance provider.Instance, models []string) Limits {
	now, sole := time.Now(), r.sole(instance)
	var live, usable []Status
	var first time.Time
	for _, account := range r.candidates(instance) {
		credential, ok := r.Credential(account)
		if !ok || !credential.held() || r.bound(instance, account, credential) != "" {
			continue
		}
		status := r.statusWith(account, credential)
		if deadFor(status, credential) {
			continue
		}
		live = append(live, status)
		if until := status.Until(sole); now.Before(until) {
			if first.IsZero() || until.Before(first) {
				first = until
			}
			continue
		}
		usable = append(usable, status)
	}
	if len(live) > 0 && len(usable) == 0 {
		return Limits{Account: first}
	}
	var limits Limits
	for _, model := range models {
		if len(usable) == 0 {
			break
		}
		var soonest Cooldown
		every := true
		for _, status := range usable {
			cooldown, ok := status.cooling(model)
			if !ok {
				every = false
				break
			}
			if soonest.Until.IsZero() || cooldown.Until.Before(soonest.Until) {
				soonest = cooldown
			}
		}
		if !every || soonest.Kind == CooldownEntitlement {
			continue
		}
		if limits.Models == nil {
			limits.Models = map[string]time.Time{}
		}
		limits.Models[model] = soonest.Until
	}
	return limits
}

// Blocked reports whether a limit the pool keeps holds back a key a request takes outside the pool for the model: a model of an account
// of the provider that carries the key is set aside, or such an account is benched as a whole for a rate limit. With it, the latest time
// one of those lifts. A key no account of the provider carries is never held back. With no model named, every model kept back by a limit
// counts
func (r *Registry) Blocked(instance provider.Instance, key, model string) (time.Time, bool) {
	until, _, blocked := r.held(instance, key, model)
	return until, blocked
}

// What Blocked reports, and whether only plans that leave the model out hold the key back, which no wait ends
func (r *Registry) held(instance provider.Instance, key, model string) (time.Time, bool, bool) {
	key, _ = ASCIIKey(strings.TrimSpace(key))
	if key == "" {
		return time.Time{}, false, false
	}
	now, sole := time.Now(), func() bool { return r.sole(instance) }
	var latest time.Time
	blocked, plans := false, true
	for _, account := range r.every(instance) {
		credential, ok := r.Credential(account)
		if !ok || r.keyOf(account, credential) != key {
			continue
		}
		status := r.statusWith(account, credential)
		if until := status.Cooled(model); !until.IsZero() {
			blocked, latest = true, later(latest, until)
			cooldown, _ := status.cooling(model)
			plans = plans && model != "" && cooldown.Kind == CooldownEntitlement
		}
		// A rate limit a stream reported with no HTTP status benches the account as a 429 does
		if status.State == Exhausted && (status.Code == 429 || status.Verdict == provider.ReasonRateLimit) {
			if until := status.Until(sole()); now.Before(until) {
				blocked, latest, plans = true, later(latest, until), false
			}
		}
	}
	return latest, blocked && plans, blocked
}

// The later of two times
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// Whether the first rate limit of a request moves on to another account at once rather than trying the account once more: the refusal
// says the account's usage allowance is spent or names a plan window that refused it, or the limit lifts later than a request waits in
// place while another account can take the request. An account with nothing to move to keeps its one more try
func (r *Registry) rotatesFirst(instance provider.Instance, failed Account, used, model string, failure *provider.APIError) bool {
	if failure.Window != "" {
		return true
	}
	code := strings.ToLower(reasonOf(failure))
	if slices.ContainsFunc(usageCodes, func(token string) bool { return strings.Contains(code, token) }) {
		return true
	}
	text := strings.ToLower(failure.Message)
	if slices.ContainsFunc(usageWords, func(token string) bool { return strings.Contains(text, token) }) {
		return true
	}
	lifts := resets(failure, time.Time{})
	return !lifts.IsZero() && time.Until(lifts) > liveWait && r.idleSibling(instance, failed, used, model)
}

// Whether another account the provider may take, with another key, is neither refused for good, benched nor holding the model back
func (r *Registry) idleSibling(instance provider.Instance, failed Account, used, model string) bool {
	sole := func() bool { return r.sole(instance) }
	for _, account := range r.candidates(instance) {
		if account.Name == failed.Name {
			continue
		}
		credential, ok := r.Credential(account)
		if !ok || !credential.held() || r.bound(instance, account, credential) != "" {
			continue
		}
		if key := r.keyOf(account, credential); key != "" && key == used {
			continue
		}
		status := r.statusWith(account, credential)
		if deadFor(status, credential) || status.State == Exhausted && time.Now().Before(status.Until(sole())) {
			continue
		}
		if status.Cooled(model).IsZero() {
			return true
		}
	}
	return false
}

// Sets the model aside on the account and on every account of the provider that carries the same key, after a refusal of the model alone:
// until its limits are reset by hand for a plan that leaves it out, otherwise until the limit lifts as the refusal states it, or for as long
// as a rate limit with no stated reset lasts by its kind, never longer than windowCap. A later bench the model already has stays. The
// names of the accounts set aside
func (r *Registry) cool(instance provider.Instance, account Account, credential Credential, used, model string, failure *provider.APIError,
	reason provider.Reason) []string {
	now := time.Now()
	prior := r.statusWith(account, credential)
	cooldown := Cooldown{Until: now.Add(entitlementBench), Code: failure.StatusCode, Kind: CooldownEntitlement}
	strikes := 0
	if reason != provider.ReasonEntitlement {
		kind, counted, lifts := benching(prior, 429, failure, reason, resets(failure, time.Time{}), now)
		if kind == "" {
			kind = CooldownWindow
		}
		if lifts.IsZero() {
			lifts = now.Add(ttl(Status{Code: 429, Kind: kind, Strikes: counted}, r.sole(instance)))
		}
		if capped := now.Add(windowCap); lifts.After(capped) {
			lifts = capped
		}
		cooldown = Cooldown{Until: lifts, Code: failure.StatusCode, Kind: kind}
		if kind == CooldownTransient {
			strikes = counted
		}
	}
	names := []string{account.Name}
	set := func(held Account, with Credential) {
		if err := r.saveWith(held, with, func(status *Status) {
			if kept, ok := status.Cooldowns[model]; !ok || !kept.Until.After(cooldown.Until) {
				status.Cooldowns[model] = cooldown
			}
			if strikes > 0 {
				status.Strikes, status.Struck = strikes, now
			}
		}); err != nil {
			log.Warn().Str("account", held.Fields.Prefix()).Err(err).Msg("A model's limit could not be kept on its account")
		}
	}
	set(account, credential)
	for _, twin := range r.twins(instance, account, used) {
		set(twin.account, twin.credential)
		names = append(names, twin.account.Name)
	}
	log.Info().Str("provider", instance.ID).Str("account", account.Name).Str("model", model).Str("kind", cooldown.Kind).
		Msg("A model is set aside on an account, which keeps serving its other models")
	return names
}

// Clears what a limit holds against the account and every account of the provider that carries the same key, once the provider says the
// limit lifted: the bench of the account and its models set aside for a limit. A refusal for good and the models a plan leaves out stay
func (r *Registry) lift(instance provider.Instance, account Account, credential Credential, used string) {
	free := func(held Account, with Credential) {
		if err := r.saveWith(held, with, func(status *Status) {
			if status.State == Exhausted {
				status.clear()
			}
			for model, cooldown := range status.Cooldowns {
				if cooldown.Kind != CooldownEntitlement {
					delete(status.Cooldowns, model)
				}
			}
		}); err != nil {
			log.Warn().Str("account", held.Fields.Prefix()).Err(err).Msg("An account's lifted limit could not be cleared")
		}
	}
	free(account, credential)
	for _, twin := range r.twins(instance, account, used) {
		free(twin.account, twin.credential)
	}
}
