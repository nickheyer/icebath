package sessions

import (
	"context"
	"errors"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Automation is a recurring wakeup a session carries besides its goal, such as a loop or a heartbeat.
type Automation struct {
	// Kind names the automation, such as "loop" or "heartbeat". It is the first half of a control action like "loop.pause".
	Kind string
	// Prompt is the text each wakeup sends to the session.
	Prompt string
	// Status is "active", "paused", or "done".
	Status string
	// Cadence is the recurrence in words, and Interval the same as a duration (zero when the agent paces itself).
	Cadence  string
	Interval time.Duration
	// Runs counts completed wakeups, and Times is the wakeup limit (zero for unlimited).
	Runs, Times int
	// Until is the stop condition checked after each wakeup.
	Until string
	// Created, Last, and Next are when the automation was set, last fired, and fires next (zero when unknown or not scheduled).
	Created, Last, Next time.Time
	// Reason says why the automation paused or stopped.
	Reason string
	// Running reports that a wakeup is in progress.
	Running bool
	// Deferred reports that wakeups are held back because the session's goal is still being pursued.
	Deferred bool
	// Actions lists the actions Automate accepts for this automation, such as "pause", "resume", and "stop".
	Actions []string
	// Mode is the loop schedule, "interval" or "paced", and empty for kinds without one.
	Mode string
	// Delay is how long the automation waits after a wakeup ends before the next one; a loop that paces itself grows it while its
	// replies stay unchanged.
	Delay time.Duration
	// Budget reports that Times is the profile's default run limit, which pauses the automation, rather than a run count asked for,
	// which ends it.
	Budget bool
	// Quiet reports that wakeups deliver only their final reply to a linked chat.
	Quiet bool
}

// Automating is implemented by registrants that keep automations on sessions.
type Automating interface {
	// Automations returns the automations session carries, in a stable order.
	Automations(ctx context.Context, cfg *config.Config, session string) ([]Automation, error)
	// Automate applies action to the automation of kind on session and returns the text that confirms it. It returns
	// ErrNoAutomation when the registrant keeps no automation of that kind.
	Automate(ctx context.Context, cfg *config.Config, session, kind, action string) (string, error)
}

// ErrNoAutomation reports that no registrant keeps an automation of the requested kind.
var ErrNoAutomation = errors.New("No automation of that kind is available.")

// Automations returns the automations every registrant keeps on session, in registration order.
func (r *Registry) Automations(ctx context.Context, cfg *config.Config, session string) ([]Automation, error) {
	var out []Automation
	for _, registrant := range r.registrants {
		automating, ok := registrant.(Automating)
		if !ok {
			continue
		}
		kept, err := automating.Automations(ctx, cfg, session)
		if err != nil {
			return nil, err
		}
		out = append(out, kept...)
	}
	return out, nil
}

// Automate applies action to the automation of kind on session through the first registrant that keeps that kind, and returns the
// text that confirms the change.
func (r *Registry) Automate(ctx context.Context, cfg *config.Config, session, kind, action string) (string, error) {
	for _, registrant := range r.registrants {
		automating, ok := registrant.(Automating)
		if !ok {
			continue
		}
		said, err := automating.Automate(ctx, cfg, session, kind, action)
		if errors.Is(err, ErrNoAutomation) {
			continue
		}
		return said, err
	}
	return "", ErrNoAutomation
}

// OnAutomated registers a non-blocking callback invoked after the automations of a session changed.
func (r *Registry) OnAutomated(changed func(session string)) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.OnAutomated(changed)
		return
	}
	r.automated = append(r.automated, changed)
}

// Automated tells the registered callbacks that the automations of session changed. Registrants call it after every change they
// store, so clients showing the session's controls stay current.
func (r *Registry) Automated(session string) {
	if r.host != nil && &r.host.Registry != r {
		r.host.Registry.Automated(session)
		return
	}
	for _, changed := range r.automated {
		changed(session)
	}
}
