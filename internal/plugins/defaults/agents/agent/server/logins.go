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

	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a retry armed for an account's reset waits again when it finds its session busy
const busyRetry = 30 * time.Second

// Retries this process armed for the accounts of its sessions to reset, by session
type accountWaits struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
}

// One retry armed, as the file keeps it: the process that armed it fires it, and the process that takes the session over from a process
// that is gone takes it too
type armedWait struct {
	Session string `json:"session_id"`
	// Profile of the session, whose folder the file is in
	Profile  string    `json:"profile"`
	Provider string    `json:"provider"`
	Account  string    `json:"account"`
	Name     string    `json:"name"`
	At       time.Time `json:"at"`
	// Key of the process that fires it
	Owner string `json:"owner"`
}

// Settings keys of a session's choice of account of a provider and what it does once that account runs out
func accountKey(id string) string {
	return providerconfig.Key + "." + id + "." + providerconfig.Account
}
func exhaustedKey(id string) string {
	return providerconfig.Key + "." + id + "." + providerconfig.OnExhausted
}

// Name a user knows an account of the provider by: its title, its own name when it has none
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

// Provider of the session the text names, as a user typed it: its id, otherwise the first provider of the kind it names. The provider the
// session runs on now for none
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

// Account of the provider the text names: its name, otherwise the one title it is shown by. An error naming what to do for none or for a
// title two accounts share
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

// Holds the session to one account of a provider, or to its rotation, and sets what it does once that account runs out, or drops the
// session's own choice. Sends the last turn again on it when asked
func (a *Agent) SetAccount(ctx context.Context, id, name, account, onExhausted string, retry, clear bool) (*agentv1.SetAccountResponse, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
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
	// What waited on the account of this provider that ran out goes on the new choice, after the turn sent again when one is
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
	// The account and what happens when it runs out are told as the settings write them, never with a variable a reference names
	out := &agentv1.SetAccountResponse{Account: cast.ToString(settings.Written(accountKey(instance.ID))),
		OnExhausted: cast.ToString(settings.Written(exhaustedKey(instance.ID))), Current: current.ID == instance.ID}
	switch {
	case clear:
		out.Said = "This session uses the account " + instance.Label() + " chooses again."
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
		switch err := a.Retry(ctx, id); {
		case err == nil:
			out.Retried = true
		case !errors.Is(err, errNothingToRetry):
			out.Warning = err.Error()
		}
	}
	return out, nil
}

// Account a session is held to, in words, for the note of its control
func accountChoice(instance provider.Instance, account string) string {
	if account == providerconfig.Rotation {
		return "the accounts that take turns"
	}
	if account == "" {
		return "the account " + instance.Label() + " chooses"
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

// Tells the session's windows once that every account its provider's choice allows is at its limit, when the turn failed on it: the
// account it is on, when the first account frees up, why, and the provider's other accounts ready now. What waits in the queue is held
// meanwhile, so it does not fail in turn
func (a *Agent) exhaustedAccount(r *run) {
	instance, route, _ := a.currentBy(r, a.viewing(r))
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
	account := credentials.Of(instance, held)
	status := a.credentials.Status(account)
	state, _ := a.credentials.State(account)
	if authFailure(state, status) {
		return
	}
	// When no single account is pinned/held yet, only treat the provider as rate-limited if at least one account
	// is actually rate- or usage-limited rather than down for auth/entitlement failures.
	if held == "" && len(instance.Accounts) > 0 {
		rateLimited := false
		for _, name := range instance.Accounts {
			acc := credentials.Of(instance, name)
			st := a.credentials.Status(acc)
			s, _ := a.credentials.State(acc)
			if s == credentials.AtLimit && !authFailure(s, st) {
				rateLimited = true
				break
			}
		}
		if !rateLimited {
			return
		}
	}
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
		Account: &agentv1.Account{Id: held, Name: accountTitle(instance, held)}, Reason: strs.Sentence(status.Message),
		OnExhausted: cmp.Or(instance.Settings.WrittenString(providerconfig.OnExhausted), providerconfig.Fail), Resets: timestamppb.New(frees)}
	for _, other := range instance.Accounts {
		if other == held {
			continue
		}
		if state, _ := a.credentials.State(credentials.Of(instance, other)); state == credentials.Ready {
			event.Ready = append(event.Ready, &agentv1.Account{Id: other, Name: accountTitle(instance, other)})
		}
		event.Rotation = event.Rotation || instance.AccountFields(other).GetBool(providerconfig.InRotation)
	}
	text := fmt.Sprintf("Your account %s at %s can't be used until %s.", bareAccount(event.Account.Name), instance.Label(), frees.Local().Format("15:04"))
	if len(event.Ready) > 0 {
		text += fmt.Sprintf(" %s is ready.", event.Ready[0].Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.notify(r, "⚠ "+text)
	r.limit = event
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Exhausted{Exhausted: event}})
}

// Name of the file in each profile's folder that keeps the retries its sessions armed for accounts to reset
const waitsFile = "account-waits.json"

// File of the retries the sessions of the profile armed for accounts to reset
func (a *Agent) waitsPath(profile string) string {
	return filepath.Join(a.config.ProfileDir(profile), waitsFile)
}

// Changes the retries the sessions of the profile armed, under the lock of its file
func (a *Agent) storeWaits(profile string, edit func(waits []armedWait) []armedWait) {
	if err := fsx.UpdateJSON(a.waitsPath(profile), 0o600, func(waits *[]armedWait) error {
		*waits = edit(*waits)
		return nil
	}); err != nil {
		log.Warn().Err(err).Msg("The retries armed for accounts could not be kept")
	}
}

// Drops the retry this process armed for the session of the profile, its timer and its record. Whether one was armed
func (a *Agent) cancelWait(profile, id string) bool {
	a.waits.mu.Lock()
	timer := a.waits.timers[id]
	delete(a.waits.timers, id)
	a.waits.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	self := a.processKey()
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		return slices.DeleteFunc(waits, func(w armedWait) bool { return w.Session == id && w.Owner == self })
	})
	return timer != nil
}

// Starts the timer of a retry a second past the reset, in place of one the session had
func (a *Agent) arm(w armedWait) {
	delay := max(time.Until(w.At.Add(time.Second)), 0)
	a.waits.mu.Lock()
	defer a.waits.mu.Unlock()
	if a.waits.timers == nil {
		a.waits.timers = map[string]*time.Timer{}
	}
	if prev := a.waits.timers[w.Session]; prev != nil {
		prev.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() { a.fire(w, timer) })
	a.waits.timers[w.Session] = timer
}

// Sends the session's last turn again once its account reset, later again while the session is busy
func (a *Agent) fire(w armedWait, timer *time.Timer) {
	a.waits.mu.Lock()
	if a.waits.timers[w.Session] != timer {
		a.waits.mu.Unlock()
		return
	}
	delete(a.waits.timers, w.Session)
	a.waits.mu.Unlock()
	if a.ctx.Err() != nil || w.Owner != a.processKey() {
		return
	}
	// The wait is this process's only while its record still names this process: one another process took up with the session, which
	// then fires it there, or one the user called off, is not sent again from here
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
		log.Info().Str("session", w.Session).Msg("A wait for an account was dropped because its session is gone")
	case errors.As(err, new(*sessions.Elsewhere)):
		// Another process took the session up meanwhile, and the wait with it
		return
	case err != nil:
		// The session could not be run now, such as while the store can't be read: the wait is tried again a little later
		log.Warn().Str("session", w.Session).Err(err).Msg("A wait for an account could not reach its session, so it waits a little longer")
		w.At = time.Now().Add(busyRetry)
		a.arm(w)
		return
	}
	if err == nil {
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			w.At = time.Now().Add(busyRetry)
			a.arm(w)
			return
		}
		if err := a.Retry(a.ctx, w.Session); err != nil {
			log.Warn().Str("session", w.Session).Err(err).Msg("A wait for an account could not send the turn again")
		}
	}
	a.storeWaits(w.Profile, func(waits []armedWait) []armedWait {
		return slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == w.Session && kept.Owner == w.Owner })
	})
}

// Sends the session's last turn again once the first account it may use frees up, or at once, or drops the retry armed
func (a *Agent) WaitAccount(ctx context.Context, id, name string, now, cancel bool) (*agentv1.WaitAccountResponse, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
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
		return out, nil
	}
	held := r.seat.AccountOn(instance.ID)
	if held == "" && instance.Pinned {
		held = instance.Account
	}
	out.Account = &agentv1.Account{Id: held, Name: accountTitle(instance, held)}
	w := armedWait{Session: id, Profile: profile, Provider: instance.ID, Account: held, Name: out.Account.Name, At: until, Owner: a.processKey()}
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		return append(slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == id }), w)
	})
	a.arm(w)
	out.State, out.RetryAt = "armed", timestamppb.New(until)
	return out, nil
}

// Takes over the retries armed for the session by a process that is gone, as this process takes the session over: they are this
// process's to fire from now on
func (a *Agent) adoptWaits(profile, session string) {
	self := a.processKey()
	var adopted []armedWait
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		for i := range waits {
			if waits[i].Session == session && waits[i].Owner != self {
				waits[i].Owner = self
				adopted = append(adopted, waits[i])
			}
		}
		return waits
	})
	for _, w := range adopted {
		a.arm(w)
	}
}

func (s *service) SetAccount(ctx context.Context, request *agentv1.SetAccountRequest) (*agentv1.SetAccountResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	return s.agent.SetAccount(ctx, request.GetSessionId(), request.GetProvider(), request.GetAccount(), request.GetOnExhausted(), request.GetRetry(),
		request.GetClear())
}

func (s *service) WaitAccount(ctx context.Context, request *agentv1.WaitAccountRequest) (*agentv1.WaitAccountResponse, error) {
	if _, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	return s.agent.WaitAccount(ctx, request.GetSessionId(), request.GetProvider(), request.GetNow(), request.GetCancel())
}
