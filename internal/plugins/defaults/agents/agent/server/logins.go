package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/credentials"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// busyRetry is the delay before retrying an armed account reset when the session is busy.
const busyRetry = 30 * time.Second

// armedTimer pairs an active retry timer with the wait record it will fire.
type armedTimer struct {
	timer *time.Timer
	wait  armedWait
}

// accountWaits tracks timers for pending account-reset retries per session.
type accountWaits struct {
	mu     sync.Mutex
	seq    uint64
	timers map[string]*armedTimer
	tokens map[string]uint64
}

// armed reports whether this process has an active account-reset timer for session id.
func (w *accountWaits) armed(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.timers[id] != nil
}

// armedWait persists a pending retry scheduled for an account reset.
type armedWait struct {
	Session string `json:"session_id"`
	// Session profile owning the storage directory.
	Profile  string    `json:"profile"`
	Provider string    `json:"provider"`
	Account  string    `json:"account"`
	Name     string    `json:"name"`
	At       time.Time `json:"at"`
	// Process key owning this timer.
	Owner string `json:"owner"`
	// Unique ID for the last user message when the wait was armed, used after a restart to verify the session did not advance.
	Message string `json:"message,omitempty"`
	// True when the wait was adopted from disk across a restart (not persisted to JSON).
	adopted bool
	// Run queue sequence and last-active timestamp at adoption time, used to detect turns that ran in this process after adoption.
	seq    int
	active time.Time
}

// lastSent returns the unique ID for the latest retryable user message, or "" if none exists or the store cannot be read.
func (a *Agent) lastSent(r *run) string {
	_, sent, err := a.sent(r)
	if err != nil || len(sent) == 0 {
		return ""
	}
	return sent[len(sent)-1].GetUid()
}

// awaitingReply reports whether message is still the latest retryable user message with no completed assistant reply after it.
func (a *Agent) awaitingReply(r *run, message string) bool {
	if message == "" {
		return false
	}
	history, sent, err := a.sent(r)
	if err != nil || len(sent) == 0 {
		return false
	}
	last := sent[len(sent)-1]
	if last.GetUid() != message {
		return false
	}
	at := slices.Index(history, last)
	if at < 0 {
		return false
	}
	for _, m := range history[at+1:] {
		if m.GetRole() != sessionsv1.Role_ROLE_ASSISTANT || m.GetFailed() || m.GetModelOnly() {
			continue
		}
		// Ledger settlement closes failed turns with a failed_turn assistant boundary, and hidden or withheld
		// rows are scaffolding rather than completed replies.
		switch m.GetDisplay() {
		case "failed_turn", "hidden", "withheld":
			continue
		}
		if sessions.TurnStatus(m.GetRole(), len(m.GetToolCalls()) > 0, m.GetFinishReason()) == sessions.StatusComplete {
			return false
		}
	}
	return true
}

// accountKey and exhaustedKey return per-provider session override keys.
func accountKey(id string) string {
	return providerconfig.Key + "." + id + "." + providerconfig.Account
}
func exhaustedKey(id string) string {
	return providerconfig.Key + "." + id + "." + providerconfig.OnExhausted
}

// accountTitle returns the display label for an account.
func accountTitle(instance provider.Instance, account string) string {
	return instance.AccountTitle(account)
}

// bareAccount strips a leading "account " prefix when prose already says "account".
func bareAccount(title string) string {
	if len(title) > 8 && strings.EqualFold(title[:8], "account ") {
		return title[8:]
	}
	return title
}

// sessionInstance resolves a provider by name or returns the session's active provider when text is empty.
func (a *Agent) sessionInstance(r *run, text string) (provider.Instance, error) {
	if text == "" {
		instance, _, err := a.currentBy(r, a.viewing(r))
		if instance.ID != "" {
			return instance, nil
		}
		return instance, err
	}
	settings := a.settings(r)
	instance, ok := a.providers.Named(settings, text)
	if !ok {
		return instance, noProvider(settings.Profile(), text)
	}
	return instance, nil
}

// accountNamed resolves an account ID or display title for instance.
func accountNamed(instance provider.Instance, text string) (string, error) {
	if slices.Contains(instance.Accounts, text) {
		return text, nil
	}
	var found []string
	for _, account := range instance.Accounts {
		if strings.EqualFold(accountTitle(instance, account), text) {
			found = append(found, account)
		}
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return "", fmt.Errorf("%s has no account named %s. Add the account in /providers.", instance.Label(), text)
	}
	return "", fmt.Errorf("%s has %d accounts named %s. Rename one in /providers, or use %s.", instance.Label(), len(found), text,
		strings.Join(found, " or "))
}

// SetAccount pins a session to an account or rotation, sets exhaustion behavior, or clears overrides, optionally retrying the last turn.
func (a *Agent) SetAccount(ctx context.Context, id, name, account, onExhausted string, retry, clear bool) (*agentv1.SetAccountResponse, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
	id = r.sessionID()
	instance, err := a.sessionInstance(r, name)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	values := map[string]any{}
	switch account = strings.TrimSpace(account); {
	case clear:
		values[accountKey(instance.ID)], values[exhaustedKey(instance.ID)] = nil, nil
	case strings.EqualFold(account, providerconfig.Rotation) || strings.EqualFold(account, "rotate"):
		values[accountKey(instance.ID)] = providerconfig.Rotation
	case account != "":
		found, err := accountNamed(instance, account)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
		}
		values[accountKey(instance.ID)] = found
	}
	switch onExhausted = strings.ToLower(strings.TrimSpace(onExhausted)); onExhausted {
	case "":
	case providerconfig.Fail, providerconfig.Rotate:
		if !clear {
			values[exhaustedKey(instance.ID)] = onExhausted
		}
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, "When an account runs out must be Stop or Move on.")
	}
	if len(values) > 0 {
		r.mu.Lock()
		r.exhausted = ""
		r.mu.Unlock()
		if err := a.keepOwn(ctx, r, values); err != nil {
			return nil, err
		}
	}
	// Release any queue hold on this provider if not immediately retrying.
	if len(values) > 0 && !retry {
		r.mu.Lock()
		var err error
		if r.heldOn == instance.ID {
			r.release()
			err = a.kick(r)
		}
		r.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
	settings := a.settings(r)
	current, _, _ := a.currentBy(r, a.viewing(r))
	// Read effective values directly from settings without expanding variable references.
	out := &agentv1.SetAccountResponse{Account: cast.ToString(settings.Written(accountKey(instance.ID))),
		OnExhausted: cast.ToString(settings.Written(exhaustedKey(instance.ID))), Current: current.ID == instance.ID}
	switch {
	case clear:
		out.Said = "This session uses the account chosen by " + instance.Label() + " again."
	case account != "":
		out.Said = "This session now uses " + accountChoice(instance, out.Account) + "."
	case onExhausted == providerconfig.Rotate:
		out.Said = "This session now moves on to the next account when one runs out."
	case onExhausted == providerconfig.Fail:
		out.Said = "This session now stops when its account runs out."
	}
	if !out.Current && out.Said != "" {
		out.Said += " It applies once the session uses " + instance.Label() + "."
	}
	if retry {
		// Cancel any armed reset wait because this call retries immediately.
		a.cancelWait(r.profileName(), id)
		switch err := a.Retry(ctx, id); {
		case err == nil:
			out.Retried = true
		case !errors.Is(err, errNothingToRetry):
			out.Warning = err.Error()
		}
	}
	return out, nil
}

// accountChoice formats a human-readable description of the active account setting.
func accountChoice(instance provider.Instance, account string) string {
	if account == providerconfig.Rotation {
		return "the rotating accounts"
	}
	if account == "" {
		return "the account chosen by " + instance.Label()
	}
	return "the account " + bareAccount(accountTitle(instance, account))
}

// authFailure reports whether the account status reflects an authentication, sign-in, or entitlement refusal
// rather than a rate or usage limit exhaustion.
func authFailure(state string, status credentials.Status) bool {
	if state == credentials.NeedsSignIn || state == credentials.Gone || status.State == credentials.Dead {
		return true
	}
	if status.Code == 401 || status.Code == 403 {
		return true
	}
	switch status.Verdict {
	case provider.ReasonAuth, provider.ReasonAuthPermanent, provider.ReasonEntitlement:
		return true
	}
	switch strings.ToLower(status.Reason) {
	case "invalid_grant", "token_expired", "token_revoked", "account_deactivated", "unauthorized", "forbidden", "missing_scopes",
		"insufficient_permissions":
		return true
	}
	return false
}

// accountLimitFailure reports whether err represents an account rate-limit, quota, or pool-exhaustion stop
// rather than a transient server overload, timeout, network drop, or local error.
func accountLimitFailure(err error) bool {
	if err == nil {
		return false
	}
	if unready, ok := errors.AsType[*credentials.Unready](err); ok {
		return unready.Stop == credentials.StopWaiting || unready.Stop == credentials.StopBilling
	}
	if signIn, ok := errors.AsType[*credentials.AuthError](err); ok {
		return credentials.Limited(signIn) || credentials.Entitlement(signIn.Code)
	}
	if apiErr, ok := errors.AsType[*provider.APIError](err); ok {
		return agentfailure.HasLimitReset(apiErr)
	}
	return false
}

// limitResetAt returns the rate-limit or quota reset timestamp for err, preferring any already-captured
// exhaustion timestamp and ignoring transient server overload backoff delays.
func limitResetAt(err error) time.Time {
	if err == nil {
		return time.Time{}
	}
	if ex, ok := errors.AsType[*exhausted](err); ok {
		return ex.resets
	}
	if unready, ok := errors.AsType[*credentials.Unready](err); ok && unready.Stop == credentials.StopWaiting {
		return unready.Frees
	}
	if signIn, ok := errors.AsType[*credentials.AuthError](err); ok && credentials.Limited(signIn) && signIn.RetryAfter > 0 {
		return time.Now().Add(signIn.RetryAfter)
	}
	if failure, ok := errors.AsType[*provider.APIError](err); ok && agentfailure.HasLimitReset(failure) {
		if reset := resetOf(failure); reset > 0 {
			return time.Now().Add(reset)
		}
	}
	return time.Time{}
}

// reportedAccountReset returns the provider-reported reset timestamp for status and model, or zero when the
// cooldown uses a synthetic local backoff TTL without a provider-supplied reset clock.
func reportedAccountReset(status credentials.Status, model string, now time.Time) time.Time {
	var reported time.Time
	if status.State == credentials.Exhausted && !status.Resets.IsZero() {
		reported = status.Resets
	}
	if model != "" {
		if cooldown, ok := status.Cooldowns[model]; ok && now.Before(cooldown.Until) && !cooldown.Resets.IsZero() {
			if reported.IsZero() || cooldown.Resets.After(reported) {
				reported = cooldown.Resets
			}
		}
		return reported
	}
	for _, cooldown := range status.Cooldowns {
		if cooldown.Kind != credentials.CooldownEntitlement && now.Before(cooldown.Until) && !cooldown.Resets.IsZero() {
			if reported.IsZero() || cooldown.Resets.After(reported) {
				reported = cooldown.Resets
			}
		}
	}
	return reported
}

// cooldownMessage returns the active per-model cooldown refusal message for status and model, or "".
func cooldownMessage(status credentials.Status, model string, now time.Time) string {
	if model != "" {
		if cooldown, ok := status.Cooldowns[model]; ok && now.Before(cooldown.Until) {
			return cooldown.Message
		}
		return ""
	}
	var latest credentials.Cooldown
	for _, cooldown := range status.Cooldowns {
		if cooldown.Kind != credentials.CooldownEntitlement && now.Before(cooldown.Until) && cooldown.Until.After(latest.Until) {
			latest = cooldown
		}
	}
	return latest.Message
}

// exhaustedAccount notifies session watchers once when every account on the failing provider is exhausted and pauses the queue.
func (a *Agent) exhaustedAccount(r *run, turnErr error, before *sentRequest) {
	settings := a.settings(r)
	r.mu.Lock()
	sent := r.sent
	r.mu.Unlock()
	route := a.failedRoute(r, settings, turnErr, sent, before)
	instance, _ := a.providers.Instance(settings, route.Provider)
	if instance.ID == "" {
		instance, route, _ = a.currentBy(r, a.viewing(r))
	}
	if instance.ID == "" {
		return
	}
	frees, limited := a.credentials.Frees(instance, route.Model)
	if !limited {
		return
	}
	held := r.seat.AccountOn(instance.ID)
	if held == "" && instance.Pinned {
		held = instance.Account
	}
	if held == "" && route.Account != "" && slices.Contains(instance.Accounts, route.Account) {
		held = route.Account
	}
	account := credentials.Of(instance, held)
	status := a.credentials.Status(account)
	state, _ := a.credentials.State(account)
	if authFailure(state, status) {
		return
	}
	now := time.Now()
	reported := reportedAccountReset(status, route.Model, now)
	modelMessage := cooldownMessage(status, route.Model, now)
	// When no single account is pinned/held yet, only treat the provider as rate-limited if at least one account
	// is actually rate- or usage-limited rather than down for auth/entitlement failures.
	if held == "" && len(instance.Accounts) > 0 {
		rateLimited := false
		var earliest time.Time
		var earliestMessage string
		for _, name := range instance.Accounts {
			acc := credentials.Of(instance, name)
			st := a.credentials.Status(acc)
			s, _ := a.credentials.State(acc)
			if s == credentials.AtLimit && !authFailure(s, st) {
				rateLimited = true
				if at := reportedAccountReset(st, route.Model, now); !at.IsZero() && (earliest.IsZero() || at.Before(earliest)) {
					earliest = at
				}
				if earliestMessage == "" {
					earliestMessage = cmp.Or(st.Message, cooldownMessage(st, route.Model, now))
				}
			}
		}
		if !rateLimited {
			return
		}
		if reported.IsZero() {
			reported = earliest
		}
		if modelMessage == "" {
			modelMessage = earliestMessage
		}
	}
	if reported.IsZero() {
		if signIn, ok := errors.AsType[*credentials.AuthError](turnErr); ok && credentials.Limited(signIn) && signIn.RetryAfter > 0 {
			reported = now.Add(signIn.RetryAfter)
		}
	}
	var turnErrMessage string
	if apiErr, ok := errors.AsType[*provider.APIError](turnErr); ok {
		raw := strings.TrimSpace(apiErr.Message)
		if apiErr.StatusCode > 0 {
			raw = strings.TrimSpace(strings.TrimPrefix(raw, fmt.Sprintf("HTTP %d:", apiErr.StatusCode)))
		}
		turnErrMessage = strings.TrimSpace(credentials.Masked(raw))
	}
	reason := cmp.Or(strs.Sentence(status.Message), strs.Sentence(modelMessage), strs.Sentence(turnErrMessage))
	key := fmt.Sprintf("%s:%s:%d", instance.ID, held, frees.Unix())
	r.mu.Lock()
	told := r.exhausted == key
	r.exhausted = key
	r.holdQueue(fmt.Sprintf("your account %s at %s can't be used", bareAccount(accountTitle(instance, held)), instance.Label()), instance.ID)
	r.mu.Unlock()
	if told {
		return
	}
	event := &agentv1.AccountExhausted{SessionId: r.sessionID(), Provider: instance.ID, ProviderTitle: instance.Label(), Kind: instance.Spec.Name,
		Account: &agentv1.Account{Id: held, Name: accountTitle(instance, held)}, Reason: reason,
		OnExhausted: cmp.Or(instance.Settings.WrittenString(providerconfig.OnExhausted), providerconfig.Fail)}
	if !reported.IsZero() {
		event.Resets = timestamppb.New(reported)
	}
	for _, other := range instance.Accounts {
		if other == held {
			continue
		}
		if state, _ := a.credentials.State(credentials.Of(instance, other)); state == credentials.Ready {
			event.Ready = append(event.Ready, &agentv1.Account{Id: other, Name: accountTitle(instance, other)})
		}
		event.Rotation = event.Rotation || instance.AccountFields(other).GetBool(providerconfig.InRotation)
	}
	// The words and the remedies name the reset on the clock of the profile's time zone.
	zone, _ := a.settings(r).Zone()
	event.Words, event.Remedies = agentfailure.ExhaustedWords(event, now, zone), agentfailure.ExhaustedRemedies(event, now, zone)
	text := fmt.Sprintf("Your account %s at %s reached its limit.", bareAccount(event.Account.Name), instance.Label())
	if !reported.IsZero() && reported.After(now) {
		text = fmt.Sprintf("Your account %s at %s can't be used until %s.", bareAccount(event.Account.Name), instance.Label(),
			reported.In(zone).Format("15:04"))
	}
	if len(event.Ready) > 0 {
		text += fmt.Sprintf(" %s is ready.", event.Ready[0].Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.warned(r, text)
	r.limit = event
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Exhausted{Exhausted: event}})
}

// waitsFile is the per-profile filename storing armed account-reset retries.
const waitsFile = "account-waits.json"

// waitsPath returns the path to the account-waits file for profile.
func (a *Agent) waitsPath(profile string) string {
	return filepath.Join(a.config.ProfileDir(profile), waitsFile)
}

// storeWaits updates the armed waits file for profile under its file lock.
func (a *Agent) storeWaits(profile string, edit func(waits []armedWait) []armedWait) {
	if err := fsx.UpdateJSON(a.waitsPath(profile), 0o600, func(waits *[]armedWait) error {
		*waits = edit(*waits)
		return nil
	}); err != nil {
		log.Warn().Err(err).Msg("Failed to save armed account waits")
	}
}

// cancelWait stops any timer and removes the armed wait for session id owned by this process.
func (a *Agent) cancelWait(profile, id string) bool {
	a.waits.mu.Lock()
	armed := a.waits.timers[id]
	delete(a.waits.timers, id)
	delete(a.waits.tokens, id)
	a.waits.mu.Unlock()
	if armed != nil {
		armed.timer.Stop()
		if armed.wait.Profile != "" {
			profile = armed.wait.Profile
		}
	}
	self := a.processKey()
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		return slices.DeleteFunc(waits, func(w armedWait) bool { return w.Session == id && w.Owner == self })
	})
	return armed != nil
}

// arm schedules a timer to fire w one second after its reset time.
func (a *Agent) arm(w armedWait) {
	delay := max(time.Until(w.At.Add(time.Second)), 0)
	a.waits.mu.Lock()
	defer a.waits.mu.Unlock()
	if a.waits.timers == nil {
		a.waits.timers = map[string]*armedTimer{}
	}
	if a.waits.tokens == nil {
		a.waits.tokens = map[string]uint64{}
	}
	if prev := a.waits.timers[w.Session]; prev != nil {
		prev.timer.Stop()
	}
	a.waits.seq++
	token := a.waits.seq
	a.waits.tokens[w.Session] = token
	a.waits.timers[w.Session] = &armedTimer{
		timer: time.AfterFunc(delay, func() {
			defer spared("retrying a reply after its account wait")
			a.fire(w, token)
		}),
		wait: w,
	}
}

// fire retries the session's last turn when an armed wait triggers, rescheduling if busy.
func (a *Agent) fire(w armedWait, token uint64) {
	a.waits.mu.Lock()
	if a.waits.timers[w.Session] == nil || a.waits.tokens[w.Session] != token {
		a.waits.mu.Unlock()
		return
	}
	delete(a.waits.timers, w.Session)
	delete(a.waits.tokens, w.Session)
	a.waits.mu.Unlock()
	if a.ctx.Err() != nil || w.Owner != a.processKey() {
		return
	}
	// Fire only if this process still owns the persisted wait.
	held := false
	a.storeWaits(w.Profile, func(waits []armedWait) []armedWait {
		held = slices.ContainsFunc(waits, func(kept armedWait) bool { return kept.Session == w.Session && kept.Owner == w.Owner })
		return waits
	})
	if !held {
		return
	}
	r, err := a.run(w.Session)
	switch {
	case errors.Is(err, sessions.ErrNotFound):
		log.Info().Str("session", w.Session).Msg("Dropped armed account wait because session no longer exists")
	case errors.As(err, new(*sessions.Elsewhere)):
		// Another process claimed the session and its wait.
		return
	case err != nil:
		// Retry later if the session could not be loaded (e.g., store unreadable).
		log.Warn().Str("session", w.Session).Err(err).Msg("Armed account wait could not load session, retrying later")
		w.At = time.Now().Add(busyRetry)
		a.arm(w)
		return
	}
	if err == nil {
		r.mu.Lock()
		busy := r.busy
		// Retry only when the last turn still failed on this wait's provider.
		// If a turn succeeded, was stopped, or failed on another provider in this process, drop the wait.
		sameProvider := r.heldOn == w.Provider ||
			(r.heldOn == "" && r.limit != nil && (r.limit.GetProvider() == "" || r.limit.GetProvider() == w.Provider) &&
				(r.sent == nil || r.sent.route.Provider == "" || r.sent.route.Provider == w.Provider))
		waiting := r.failed && sameProvider
		ranHere := r.seq != w.seq || r.sent != nil || !r.touched.IsZero() || (!w.active.IsZero() && !r.life.active.Equal(w.active))
		r.mu.Unlock()
		// In-memory failure state is lost across restarts, so an adopted wait falls back to the stored transcript
		// only if no turn has run in this process yet and no assistant reply completed after the failed message.
		if !busy && !waiting && w.adopted && !ranHere && w.Message != "" {
			waiting = a.awaitingReply(r, w.Message)
		}
		switch {
		case busy:
			w.At = time.Now().Add(busyRetry)
			a.arm(w)
			return
		case !waiting:
			log.Info().Str("session", w.Session).Str("provider", w.Provider).
				Msg("Dropped armed account wait because the failed turn is no longer pending")
		default:
			if err := a.Retry(a.ctx, w.Session); err != nil {
				log.Warn().Str("session", w.Session).Err(err).Msg("Armed account wait failed to retry turn")
			}
		}
	}
	a.storeWaits(w.Profile, func(waits []armedWait) []armedWait {
		return slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == w.Session && kept.Owner == w.Owner })
	})
}

// WaitAccount arms, triggers immediately, or cancels an automatic retry when an account's rate limit resets.
func (a *Agent) WaitAccount(ctx context.Context, id, name string, now, cancel bool) (*agentv1.WaitAccountResponse, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
	id = r.sessionID()
	out := &agentv1.WaitAccountResponse{State: "idle"}
	profile := r.profileName()
	if cancel {
		if a.cancelWait(profile, id) {
			out.State = "cancelled"
		}
		return out, nil
	}
	if now {
		a.cancelWait(profile, id)
		if err := a.Retry(ctx, id); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		out.State = "retried"
		return out, nil
	}
	instance, err := a.sessionInstance(r, name)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	model := ""
	if current, route, _ := a.currentBy(r, a.viewing(r)); current.ID == instance.ID {
		model = route.Model
	}
	until, limited := a.credentials.Frees(instance, model)
	if !limited {
		if _, err := a.credentials.View(instance, model, "", nil); err == nil {
			a.cancelWait(profile, id)
			if err := a.Retry(ctx, id); err != nil {
				return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
			}
			out.State = "retried"
		}
		return out, nil
	}
	held := r.seat.AccountOn(instance.ID)
	if held == "" && instance.Pinned {
		held = instance.Account
	}
	out.Account = &agentv1.Account{Id: held, Name: accountTitle(instance, held)}
	w := armedWait{Session: id, Profile: profile, Provider: instance.ID, Account: held, Name: out.Account.Name, At: until, Owner: a.processKey(),
		Message: a.lastSent(r)}
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		return append(slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == id }), w)
	})
	a.arm(w)
	out.State, out.RetryAt = "armed", timestamppb.New(until)
	return out, nil
}

// adoptWaits claims pending account waits for session from exited processes and arms their timers.
func (a *Agent) adoptWaits(profile, session string) {
	self := a.processKey()
	var seq int
	var active time.Time
	if r := a.here(session); r != nil {
		r.mu.Lock()
		seq, active = r.seq, r.life.active
		r.mu.Unlock()
	}
	var adopted []armedWait
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		for i := range waits {
			if waits[i].Session == session && waits[i].Owner != self {
				waits[i].Owner = self
				w := waits[i]
				w.adopted, w.seq, w.active = true, seq, active
				adopted = append(adopted, w)
			}
		}
		return waits
	})
	for _, w := range adopted {
		a.arm(w)
	}
}

// carryWaits moves any active account-reset wait timer and persisted record from previous onto next after compaction.
func (a *Agent) carryWaits(profile, previous, next string) {
	if previous == "" || next == "" || previous == next {
		return
	}
	a.waits.mu.Lock()
	armed := a.waits.timers[previous]
	if armed != nil {
		armed.timer.Stop()
		delete(a.waits.timers, previous)
		delete(a.waits.tokens, previous)
	}
	a.waits.mu.Unlock()
	if armed == nil {
		return
	}
	wait := armed.wait
	wait.Session = next
	wait.Profile = cmp.Or(wait.Profile, profile)
	self := a.processKey()
	a.storeWaits(wait.Profile, func(waits []armedWait) []armedWait {
		waits = slices.DeleteFunc(waits, func(w armedWait) bool { return w.Session == next && w.Owner == self })
		updated := false
		for i := range waits {
			if waits[i].Session == previous && waits[i].Owner == self {
				waits[i].Session = next
				updated = true
			}
		}
		if !updated {
			waits = append(waits, wait)
		}
		return waits
	})
	a.arm(wait)
}

// moveWaits rewrites any armed account-reset wait for session id when the session moves from one profile to another, updating both
// the in-memory timer and the per-profile wait files.
func (a *Agent) moveWaits(id, from, to string) {
	if id == "" || from == "" || to == "" || from == to {
		return
	}
	self := a.processKey()
	a.waits.mu.Lock()
	armed := a.waits.timers[id]
	if armed != nil {
		armed.timer.Stop()
		delete(a.waits.timers, id)
		delete(a.waits.tokens, id)
	}
	a.waits.mu.Unlock()
	var moved []armedWait
	a.storeWaits(from, func(waits []armedWait) []armedWait {
		var kept []armedWait
		for _, w := range waits {
			if w.Session == id {
				w.Profile = to
				moved = append(moved, w)
				continue
			}
			kept = append(kept, w)
		}
		return kept
	})
	if armed != nil {
		wait := armed.wait
		wait.Profile = to
		if !slices.ContainsFunc(moved, func(w armedWait) bool { return w.Owner == self }) {
			moved = append(moved, wait)
		}
		a.arm(wait)
	}
	if len(moved) > 0 {
		a.storeWaits(to, func(waits []armedWait) []armedWait {
			waits = slices.DeleteFunc(waits, func(w armedWait) bool { return w.Session == id })
			return append(waits, moved...)
		})
	}
}

// SetAccount pins the session's account for a provider, and retries its last reply when asked, once per request ID.
func (s *service) SetAccount(ctx context.Context, request *agentv1.SetAccountRequest) (*agentv1.SetAccountResponse, error) {
	return once(ctx, s.agent, &s.keyed.setAccount, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.SetAccountResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			return s.agent.SetAccount(ctx, r.sessionID(), request.GetProvider(), request.GetAccount(), request.GetOnExhausted(),
				request.GetRetry(), request.GetClear())
		})
}

// WaitAccount retries the session's last reply now, arms its retry for when the account frees, or cancels that, once per request ID.
func (s *service) WaitAccount(ctx context.Context, request *agentv1.WaitAccountRequest) (*agentv1.WaitAccountResponse, error) {
	return once(ctx, s.agent, &s.keyed.waitAccount, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.WaitAccountResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			return s.agent.WaitAccount(ctx, r.sessionID(), request.GetProvider(), request.GetNow(), request.GetCancel())
		})
}
