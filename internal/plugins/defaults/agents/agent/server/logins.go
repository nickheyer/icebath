package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a retry armed for a login's reset waits again when it finds its session busy
const busyRetry = 30 * time.Second

// Retries sessions armed for their logins to reset, by session
type loginWaits struct {
	mu     sync.Mutex
	timers map[string]*time.Timer
}

// One retry armed, as the file keeps it so a restart arms it again
type armedWait struct {
	Session string `json:"session_id"`
	// Profile of the session, whose folder the file is in
	Profile  string    `json:"profile"`
	Provider string    `json:"provider"`
	Login    string    `json:"login"`
	Name     string    `json:"name"`
	At       time.Time `json:"at"`
}

// Settings keys of a session's choice of login of a provider and what it does once that login runs out
func loginKey(id string) string {
	return providerconfig.Key + "." + id + "." + providerconfig.Account
}
func exhaustedKey(id string) string {
	return providerconfig.Key + "." + id + "." + providerconfig.OnExhausted
}

// Name an account of the provider is shown by, as its title is written, its own name when it has no title
func loginName(instance provider.Instance, account string) string {
	return instance.AccountTitle(account)
}

// Instance of the provider the name picks for the session, its current one when empty
func (a *Agent) sessionInstance(r *run, name string) (provider.Instance, error) {
	if name == "" {
		// The provider the session runs on, even while its login refuses the route
		instance, _, err := a.current(r)
		if instance.ID != "" {
			return instance, nil
		}
		return instance, err
	}
	settings := a.settings(r)
	instance, ok := a.provider(settings, name)
	if !ok {
		return instance, noProvider(settings.Profile(), name)
	}
	return instance, nil
}

// Holds the session to one login of a provider, or its rotation, and sets what it does once that login runs out, or drops the session's
// own choice; sends the last turn again on it when asked
func (a *Agent) SetLogin(ctx context.Context, id, name, login, onExhausted string, retry, clear bool) (*agentv1.SetLoginResponse, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
	instance, err := a.sessionInstance(r, name)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	values := map[string]any{}
	switch login = strings.TrimSpace(login); {
	case clear:
		values[loginKey(instance.ID)], values[exhaustedKey(instance.ID)] = nil, nil
	case strings.EqualFold(login, providerconfig.Rotation) || strings.EqualFold(login, "rotate"):
		values[loginKey(instance.ID)] = providerconfig.Rotation
	case login != "":
		found := ""
		for _, account := range instance.Accounts {
			if account == login || strings.EqualFold(loginName(instance, account), login) {
				found = account
			}
		}
		if found == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Sprintf("%s has no account named %s. /providers adds one.", instance.Label(), login))
		}
		values[loginKey(instance.ID)] = found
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
	// What waited on the login of this provider that ran out goes on the new choice, after the turn sent again when one is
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
	current, _, _ := a.current(r)
	// The account and what happens when it runs out are told as the settings write them, never with a variable a reference names
	out := &agentv1.SetLoginResponse{Login: cast.ToString(settings.Written(loginKey(instance.ID))),
		OnExhausted: cast.ToString(settings.Written(exhaustedKey(instance.ID))), Current: current.ID == instance.ID}
	switch {
	case clear:
		out.Said = "Account is back to the one " + instance.Label() + " chooses, in this chat."
	case login != "":
		out.Said = "Account is now " + accountWords(instance, out.Login) + " in this chat."
	case onExhausted == providerconfig.Rotate:
		out.Said = "This chat now moves on to the next account that takes turns when one runs out."
	case onExhausted == providerconfig.Fail:
		out.Said = "This chat now stops when its account runs out."
	}
	if !out.Current && out.Said != "" {
		out.Said += " It applies once the chat uses " + instance.Label() + "."
	}
	if retry {
		switch err := a.Retry(id); {
		case err == nil:
			out.Retried = true
		case !errors.Is(err, errNothingToRetry):
			out.Warning = err.Error()
		}
	}
	return out, nil
}

// Tells the session's windows once that the login it is held to ran out, when the turn failed on it: when it resets, why, and the
// provider's other logins ready now. What waits in the queue is held meanwhile, so it does not fail on the login in turn
func (a *Agent) exhaustedLogin(r *run) {
	instance, err := a.sessionInstance(r, "")
	if err != nil || !instance.Pinned {
		return
	}
	account := credentials.Of(instance, instance.Account)
	status := credentials.StatusOf(account)
	if status.State != credentials.Exhausted && status.State != credentials.Dead {
		return
	}
	resets := status.Until(false)
	key := fmt.Sprintf("%s:%s:%d", instance.ID, instance.Account, resets.Unix())
	r.mu.Lock()
	told := r.exhausted == key
	r.exhausted = key
	r.hold(fmt.Sprintf("your account %s at %s can't be used", loginName(instance, instance.Account), instance.Label()), instance.ID)
	r.mu.Unlock()
	if told {
		return
	}
	event := &agentv1.LoginExhausted{SessionId: r.sessionID(), Provider: instance.ID, ProviderTitle: instance.Label(), Kind: instance.Spec.Name,
		Login: &agentv1.Login{Id: instance.Account, Name: loginName(instance, instance.Account)}, Reason: cmp.Or(status.Reason, status.Message),
		OnExhausted: cmp.Or(instance.Settings.WrittenString(providerconfig.OnExhausted), providerconfig.Fail)}
	if !resets.IsZero() {
		event.Resets = timestamppb.New(resets)
	}
	for _, other := range instance.Accounts {
		if other == instance.Account {
			continue
		}
		if state, _ := a.credentials.State(credentials.Of(instance, other)); state == credentials.Ready {
			event.Ready = append(event.Ready, &agentv1.Login{Id: other, Name: loginName(instance, other)})
		}
		event.Rotation = event.Rotation || instance.AccountFields(other).GetBool(providerconfig.InRotation)
	}
	when := ""
	if !resets.IsZero() {
		when = " until " + resets.Local().Format("15:04")
	}
	text := fmt.Sprintf("Your account %s at %s can't be used%s.", event.Login.Name, instance.Label(), when)
	if len(event.Ready) > 0 {
		text += fmt.Sprintf(" Type /model --login %s to switch to %s.", strs.Quote(event.Ready[0].Name), event.Ready[0].Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	a.notify(r, "⚠ "+text)
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Exhausted{Exhausted: event}})
}

// Name of the file in each profile's folder that keeps the retries its sessions armed for logins to reset
const waitsFile = "login-waits.json"

// File of the retries the sessions of the profile armed for logins to reset
func (a *Agent) waitsPath(profile string) string {
	return filepath.Join(a.config.ProfileDir(profile), waitsFile)
}

// Changes the retries the sessions of the profile armed, under the lock of its file
func (a *Agent) storeWaits(profile string, edit func(waits []armedWait) []armedWait) {
	path := a.waitsPath(profile)
	release, err := fsx.Lock(context.Background(), path+".lock", 10*time.Second)
	if err != nil {
		log.Warn().Err(err).Msg("The armed login retries could not be locked")
		return
	}
	defer release()
	var waits []armedWait
	if data, err := os.ReadFile(path); err == nil {
		json.Unmarshal(data, &waits)
	}
	waits = edit(waits)
	data, _ := json.Marshal(waits)
	if err := fsx.Write(path, data, 0o600); err != nil {
		log.Warn().Err(err).Msg("The armed login retries could not be kept")
	}
}

// Drops the retry the session of the profile armed, its timer and its record; whether one was armed
func (a *Agent) cancelWait(profile, id string) bool {
	a.waits.mu.Lock()
	timer := a.waits.timers[id]
	delete(a.waits.timers, id)
	a.waits.mu.Unlock()
	if timer != nil {
		timer.Stop()
	}
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		return slices.DeleteFunc(waits, func(w armedWait) bool { return w.Session == id })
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

// Sends the session's last turn again once its login reset, later again while the session is busy
func (a *Agent) fire(w armedWait, timer *time.Timer) {
	a.waits.mu.Lock()
	if a.waits.timers[w.Session] != timer {
		a.waits.mu.Unlock()
		return
	}
	delete(a.waits.timers, w.Session)
	a.waits.mu.Unlock()
	if a.ctx.Err() != nil {
		return
	}
	if r, err := a.run(w.Session); err == nil {
		r.mu.Lock()
		busy := r.busy
		r.mu.Unlock()
		if busy {
			w.At = time.Now().Add(busyRetry)
			a.arm(w)
			return
		}
		if err := a.Retry(w.Session); err != nil {
			log.Warn().Str("session", w.Session).Err(err).Msg("A login wait could not retry the turn")
		}
	} else {
		log.Info().Str("session", w.Session).Msg("A login wait was dropped: the session is gone")
	}
	a.storeWaits(w.Profile, func(waits []armedWait) []armedWait {
		return slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == w.Session })
	})
}

// Sends the session's last turn again once the login it is held to resets, or at once, or drops the retry armed
func (a *Agent) WaitLogin(ctx context.Context, id, name string, now, cancel bool) (*agentv1.WaitLoginResponse, error) {
	r, err := a.run(id)
	if err != nil {
		return nil, err
	}
	out := &agentv1.WaitLoginResponse{State: "idle"}
	profile := r.profileName()
	if cancel {
		if a.cancelWait(profile, id) {
			out.State = "cancelled"
		}
		return out, nil
	}
	if now {
		a.cancelWait(profile, id)
		if err := a.Retry(id); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		out.State = "retried"
		return out, nil
	}
	instance, err := a.sessionInstance(r, name)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if !instance.Pinned {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Sprintf("This session uses no single %s account, so there is none to wait for.", instance.Label()))
	}
	out.Login = &agentv1.Login{Id: instance.Account, Name: loginName(instance, instance.Account)}
	_, until := a.credentials.State(credentials.Of(instance, instance.Account))
	if until.IsZero() {
		return out, nil
	}
	w := armedWait{Session: id, Profile: profile, Provider: instance.ID, Login: instance.Account, Name: out.Login.Name, At: until}
	a.storeWaits(profile, func(waits []armedWait) []armedWait {
		return append(slices.DeleteFunc(waits, func(kept armedWait) bool { return kept.Session == id }), w)
	})
	a.arm(w)
	out.State, out.RetryAt = "armed", timestamppb.New(until)
	return out, nil
}

// Arms again the retries the sessions of every profile armed before this process started
func (a *Agent) rearmWaits() {
	folders, err := os.ReadDir(filepath.Dir(a.config.ProfileDir(a.config.Profile())))
	if err != nil {
		return
	}
	for _, folder := range folders {
		if !folder.IsDir() {
			continue
		}
		data, err := os.ReadFile(a.waitsPath(folder.Name()))
		if err != nil {
			continue
		}
		var waits []armedWait
		if json.Unmarshal(data, &waits) != nil {
			continue
		}
		for _, w := range waits {
			w.Profile = folder.Name()
			a.arm(w)
		}
	}
}

func (s *service) SetLogin(ctx context.Context, request *agentv1.SetLoginRequest) (*agentv1.SetLoginResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	return s.agent.SetLogin(ctx, request.GetSessionId(), request.GetProvider(), request.GetLogin(), request.GetOnExhausted(), request.GetRetry(),
		request.GetClear())
}

func (s *service) WaitLogin(ctx context.Context, request *agentv1.WaitLoginRequest) (*agentv1.WaitLoginResponse, error) {
	if err := s.agent.scoped(ctx, request.GetProfile(), request.GetSessionId()); err != nil {
		return nil, err
	}
	return s.agent.WaitLogin(ctx, request.GetSessionId(), request.GetProvider(), request.GetNow(), request.GetCancel())
}
