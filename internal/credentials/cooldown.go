package credentials

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Model cooldown durations: entitlement denials persist until manual reset, while rate-limit windows are capped at 8 days.
const (
	entitlementBench = 365 * 24 * time.Hour
	windowCap        = 8 * 24 * time.Hour
	// Maximum wait retried on the same account before switching to another idle account.
	liveWait = time.Minute
)

// AccountWindows lists plan windows that apply to the entire account rather than a single model.
var AccountWindows = []string{"five_hour", "seven_day"}

// accountBillingCodes and accountBillingWords identify account-wide credit/billing exhaustion rather than per-model quota windows.
var (
	accountBillingCodes = sync.OnceValue(func() map[string]bool {
		return map[string]bool{
			"insufficient_quota":              true,
			"billing_hard_limit_reached":      true,
			"billing_not_active":              true,
			"payment_required":                true,
			"credit_balance_too_low":          true,
			"insufficient_balance":            true,
			"insufficient_credits":            true,
			"insufficient_g1_credits_balance": true,
			"balance_depleted":                true,
			"account_deactivated":             true,
			"delinquent":                      true,
		}
	})
	accountBillingWords = []string{
		"credit balance", "insufficient credits", "credits exhausted", "credits have been exhausted",
		"account balance is too low", "insufficient balance", "insufficient funds", "out of funds",
		"run out of funds", "top up your credits", "billing hard limit", "spending limit", "budget limit",
		"account is deactivated",
	}
)

// accountWideBilling reports whether failure reflects account-wide billing or credit exhaustion rather than a per-model quota window.
func accountWideBilling(failure *provider.APIError) bool {
	if failure.StatusCode == 402 || slices.Contains(AccountWindows, strings.ToLower(strings.TrimSpace(failure.Window))) {
		return true
	}
	if accountBillingCodes()[strings.ToLower(strings.TrimSpace(reasonOf(failure)))] {
		return true
	}
	lower := strings.ToLower(failure.Message)
	return slices.ContainsFunc(accountBillingWords, func(word string) bool { return strings.Contains(lower, word) })
}

// usageCodes and usageWords identify quota-exhaustion responses that trigger immediate rotation.
var (
	usageCodes = []string{"usage_limit_reached", "gousagelimit"}
	usageWords = []string{"usage limit reached", "usage limit has been reached"}
)

// Cooldown records a model-specific temporary block on an account.
type Cooldown struct {
	Until   time.Time `json:"until"`
	Resets  time.Time `json:"resets,omitzero"`
	Code    int       `json:"code,omitempty"`
	Kind    string    `json:"kind,omitempty"`
	Message string    `json:"message,omitempty"`
}

// cooling returns the active cooldown for model, or false if expired or absent.
func (s Status) cooling(model string) (Cooldown, bool) {
	cooldown, ok := s.Cooldowns[model]
	return cooldown, ok && time.Now().Before(cooldown.Until)
}

// Cooled returns when model becomes available again, or the latest non-entitlement model cooldown when model is empty.
func (s Status) Cooled(model string) time.Time {
	cooldown, _ := s.cooling(model)
	if model == "" {
		cooldown, _ = s.limited()
	}
	return cooldown.Until
}

// limited returns the latest active non-entitlement model cooldown.
func (s Status) limited() (Cooldown, bool) {
	var latest Cooldown
	for name := range s.Cooldowns {
		if cooldown, ok := s.cooling(name); ok && cooldown.Kind != CooldownEntitlement && cooldown.Until.After(latest.Until) {
			latest = cooldown
		}
	}
	return latest, !latest.Until.IsZero()
}

// Limits summarizes account-wide and per-model cooldowns across a provider's usable accounts.
type Limits struct {
	// Account is when the first blocked account becomes available if all usable accounts are in cooldown.
	Account time.Time
	// Models maps each requested model to its soonest active cooldown if blocked on all usable accounts, excluding entitlement denials.
	Models map[string]Cooldown
}

// Limits returns active account-wide or per-model cooldowns for models across instance's usable accounts without mutating state.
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
			limits.Models = map[string]Cooldown{}
		}
		limits.Models[model] = soonest
	}
	return limits
}

// Blocked reports whether key is currently in cooldown or rate-limited on any account of instance for model.
func (r *Registry) Blocked(instance provider.Instance, key, model string) (time.Time, bool) {
	until, _, blocked := r.held(instance, key, model)
	return until, blocked
}

// held returns the latest block time, whether only entitlement denials apply, and whether key is blocked.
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
		// Streamed rate limits without an HTTP status code still bench the account like a 429.
		if status.State == Exhausted && (status.Code == 429 || status.Verdict == provider.ReasonRateLimit) {
			if until := status.Until(sole()); now.Before(until) {
				blocked, latest, plans = true, later(latest, until), false
			}
		}
	}
	return latest, blocked && plans, blocked
}

// later returns the later of a and b.
func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// rotatesFirst reports whether an initial rate limit should switch accounts immediately rather than retrying once.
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

// idleSibling reports whether another usable account with a different key can serve model now.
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

// cool applies a model-only cooldown across account and all sibling accounts sharing used key, returning affected account names.
func (r *Registry) cool(instance provider.Instance, account Account, credential Credential, used, model string, failure *provider.APIError,
	reason provider.Reason) []string {
	now := time.Now()
	prior := r.statusWith(account, credential)
	held := secrets(account, credential, used)
	message := Masked(failure.Message, held...)
	cooldown := Cooldown{Until: now.Add(entitlementBench), Code: failure.StatusCode, Kind: CooldownEntitlement, Message: message}
	strikes := 0
	if reason != provider.ReasonEntitlement {
		reported := resets(failure, time.Time{})
		kind, counted, lifts := benching(prior, 429, failure, reason, reported, now)
		if kind == "" {
			kind = CooldownWindow
		}
		code := failure.StatusCode
		if code == 0 {
			code = 429
		}
		if lifts.IsZero() {
			reported = time.Time{}
			lifts = now.Add(ttl(Status{Code: code, Verdict: reason, Unverified: reason == provider.ReasonBilling && failure.Unverified,
				Kind: kind, Strikes: counted}, r.sole(instance)))
		}
		if capped := now.Add(windowCap); lifts.After(capped) {
			lifts = capped
			if !reported.IsZero() && reported.After(capped) {
				reported = capped
			}
		}
		cooldown = Cooldown{Until: lifts, Resets: reported, Code: failure.StatusCode, Kind: kind, Message: message}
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
			log.Warn().Str("account", held.Fields.Prefix()).Err(err).Msg("Failed to save model cooldown on account")
		}
	}
	set(account, credential)
	for _, twin := range r.twins(instance, account, used) {
		set(twin.account, twin.credential)
		names = append(names, twin.account.Name)
	}
	log.Info().Str("provider", instance.ID).Str("account", account.Name).Str("model", model).Str("kind", cooldown.Kind).
		Msg("Model placed in cooldown on account; other models remain active")
	if reason != provider.ReasonEntitlement {
		r.benchedModel(instance, account, model, cooldown, reason)
	}
	return names
}

// lift clears account-wide exhaustion and non-entitlement model cooldowns across account and twin accounts sharing used key.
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
			log.Warn().Str("account", held.Fields.Prefix()).Err(err).Msg("Failed to clear lifted cooldown on account")
		}
	}
	free(account, credential)
	for _, twin := range r.twins(instance, account, used) {
		free(twin.account, twin.credential)
	}
}
