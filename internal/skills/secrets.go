package skills

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// SecretWait caps how long a skill secret prompt waits for an answer.
const SecretWait = 2 * time.Minute

// Secret prompt outcomes reported to human input hooks.
const (
	secretProvided  = "provided"
	secretSkipped   = "skipped"
	secretTimedOut  = "timeout"
	secretCancelled = "cancelled"
)

// Errors explaining why a skill secret prompt produced no value.
var (
	// ErrSecretUnheard means no client was listening for skill secret prompts in the profile.
	ErrSecretUnheard = errors.New("No icebath client was connected to ask for the secret.")
	// ErrSecretSkipped means the person declined to enter the secret.
	ErrSecretSkipped = errors.New("Secret setup was skipped.")
	// ErrSecretTimedOut means nobody answered the prompt in time.
	ErrSecretTimedOut error = secretTimeout{}
)

// secretTimeout is the error type behind ErrSecretTimedOut. Its text names SecretWait in words when it is read.
type secretTimeout struct{}

func (secretTimeout) Error() string {
	return "Nobody entered the secret within " + strs.Span(SecretWait) + "."
}

// SecretAsk describes a pending masked prompt for a secret that a skill being loaded needs.
type SecretAsk struct {
	ID string
	// Profile and session whose skill load is waiting, or an empty session outside a session.
	Profile, Session string
	// Skill that declared the variable.
	Skill    string
	Variable Variable
	// When the prompt opened and when it expires unanswered.
	At, Expires time.Time
}

// SecretEvent delivers either a new prompt or the Settled ID of a prompt to dismiss.
type SecretEvent struct {
	Ask     SecretAsk
	Settled string
}

// pendingSecret tracks an open prompt. done closes once it settles, after which value and answered are final.
type pendingSecret struct {
	ask      SecretAsk
	done     chan struct{}
	value    string
	answered bool
}

// secretListener is a subscribed client receiving SecretEvents for one profile.
type secretListener struct {
	profile string
	events  chan SecretEvent
}

// secretAsks coordinates pending skill secret prompts across listening clients.
type secretAsks struct {
	mu        sync.Mutex
	waiting   map[string]*pendingSecret
	listening map[int]secretListener
	next      int
}

// secrets returns the shared secret prompt broker, creating it on first use.
func (r *Registry) secrets() *secretAsks {
	st := r.shared()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.secrets == nil {
		st.secrets = &secretAsks{waiting: map[string]*pendingSecret{}, listening: map[int]secretListener{}}
	}
	return st.secrets
}

// tell broadcasts event to every listener for profile. A listener whose buffer is full is unsubscribed and its channel closed
// rather than silently missing the event, so its client reconnects and resynchronizes with the prompts it still shows. Caller holds
// a.mu.
func (a *secretAsks) tell(profile string, event SecretEvent) {
	for id, listener := range a.listening {
		if listener.profile != profile {
			continue
		}
		select {
		case listener.events <- event:
		default:
			delete(a.listening, id)
			close(listener.events)
		}
	}
}

// heard reports whether any listener is subscribed for profile. Caller holds a.mu.
func (a *secretAsks) heard(profile string) bool {
	for _, listener := range a.listening {
		if listener.profile == profile {
			return true
		}
	}
	return false
}

// open returns the unsettled prompt for the variable named name in profile, or nil. Caller holds a.mu.
func (a *secretAsks) open(profile, name string) *pendingSecret {
	for _, pending := range a.waiting {
		if pending.ask.Profile == profile && pending.ask.Variable.Name == name {
			return pending
		}
	}
	return nil
}

// settle records the outcome of pending, wakes everyone waiting on it and tells listeners to dismiss it, reporting false when it had
// already settled. Caller holds a.mu.
func (a *secretAsks) settle(pending *pendingSecret, value string, answered bool) bool {
	select {
	case <-pending.done:
		return false
	default:
	}
	pending.value, pending.answered = value, answered
	close(pending.done)
	delete(a.waiting, pending.ask.ID)
	a.tell(pending.ask.Profile, SecretEvent{Settled: pending.ask.ID})
	return true
}

// AskSecret broadcasts a masked prompt for variable to the profile's listening clients and waits up to SecretWait for an answer.
// A load that needs a variable another load is already asking for in the profile waits on that prompt instead of opening a second
// one. It returns ErrSecretUnheard when no client listens, ErrSecretSkipped when the answer is empty, ErrSecretTimedOut when nobody
// answers, or the context error when the turn is cancelled. The value never enters the transcript or the model's context.
func (r *Registry) AskSecret(ctx context.Context, cfg *config.Config, session, skill string, variable Variable) (string, error) {
	a := r.secrets()
	now := time.Now()
	ask := SecretAsk{ID: strs.Random(8), Profile: cfg.Profile(), Session: session, Skill: skill, Variable: variable, At: now,
		Expires: now.Add(SecretWait)}
	a.mu.Lock()
	if !a.heard(ask.Profile) {
		a.mu.Unlock()
		return "", ErrSecretUnheard
	}
	pending := a.open(ask.Profile, variable.Name)
	if pending != nil {
		a.mu.Unlock()
		return a.joined(ctx, pending)
	}
	pending = &pendingSecret{ask: ask, done: make(chan struct{})}
	a.waiting[ask.ID] = pending
	a.tell(ask.Profile, SecretEvent{Ask: ask})
	a.mu.Unlock()
	h := r.shared().hooks
	turn := hooks.TurnOf(ctx)
	human := hooks.HumanInput{Kind: "secret", ID: ask.ID, Session: cmp.Or(session, turn.Session), SessionKey: cmp.Or(session, turn.Session),
		Platform: turn.Platform, Prompt: SecretQuestion(skill, variable), Turn: turn.ID, Call: hooks.CallOf(ctx), DataUse: turn.DataUse}
	if h != nil {
		h.Fire(ctx, cfg, human)
	}
	wait, cancel := context.WithTimeout(ctx, SecretWait)
	defer cancel()
	select {
	case <-pending.done:
	case <-wait.Done():
	}
	a.mu.Lock()
	// An answer that arrived as the deadline fired has already settled the prompt and is kept.
	a.settle(pending, "", false)
	value, answered := strings.TrimSpace(pending.value), pending.answered
	a.mu.Unlock()
	outcome, err := secretTimedOut, ErrSecretTimedOut
	switch {
	case value != "":
		outcome, err = secretProvided, nil
	case answered:
		outcome, err = secretSkipped, ErrSecretSkipped
	case ctx.Err() != nil:
		outcome, err = secretCancelled, ctx.Err()
	}
	if h != nil {
		h.Fire(context.WithoutCancel(ctx), cfg, hooks.HumanAnswered{HumanInput: human, Outcome: outcome})
	}
	return value, err
}

// joined waits on a prompt another skill load opened and returns its outcome, or the context error when this load is cancelled first.
func (a *secretAsks) joined(ctx context.Context, pending *pendingSecret) (string, error) {
	select {
	case <-pending.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	a.mu.Lock()
	value, answered := strings.TrimSpace(pending.value), pending.answered
	a.mu.Unlock()
	switch {
	case value != "":
		return value, nil
	case answered:
		return "", ErrSecretSkipped
	}
	return "", ErrSecretTimedOut
}

// SecretAsks subscribes to skill secret prompt events for profile. Prompts already open are sent first, and IDs in shown that
// are no longer open are sent as settled. The returned function unsubscribes and closes the channel.
func (r *Registry) SecretAsks(profile string, shown []string) (<-chan SecretEvent, func()) {
	a := r.secrets()
	a.mu.Lock()
	events := make(chan SecretEvent, 16+len(a.waiting)+len(shown))
	id := a.next
	a.next++
	a.listening[id] = secretListener{profile: profile, events: events}
	for _, pending := range a.waiting {
		if pending.ask.Profile == profile {
			events <- SecretEvent{Ask: pending.ask}
		}
	}
	for _, ask := range shown {
		if pending, ok := a.waiting[ask]; !ok || pending.ask.Profile != profile {
			events <- SecretEvent{Settled: ask}
		}
	}
	a.mu.Unlock()
	return events, func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		// tell already closed the channel of a listener it dropped.
		if _, open := a.listening[id]; open {
			delete(a.listening, id)
			close(events)
		}
	}
}

// AnswerSecret delivers value (empty to skip) to the open prompt id in profile, returning false if it is gone or already answered.
func (r *Registry) AnswerSecret(profile, id, value string) bool {
	a := r.secrets()
	a.mu.Lock()
	defer a.mu.Unlock()
	pending, ok := a.waiting[id]
	if !ok || pending.ask.Profile != profile {
		return false
	}
	return a.settle(pending, value, true)
}

// SecretQuestion returns the prompt text shown when asking for variable on behalf of skill.
func SecretQuestion(skill string, variable Variable) string {
	text := fmt.Sprintf("The %s skill needs %s. %s", skill, variable.Name, strs.Sentence(variable.Prompt))
	if variable.For != "" {
		text += " It is needed for " + strings.TrimRight(variable.For, ".") + "."
	}
	if variable.Help != "" {
		text += "\n" + variable.Help
	}
	return text + "\nThe value is saved in this profile and never shown to the model. Leave it empty to skip."
}
