package pausing

import (
	"errors"
	"strings"
	"time"
)

// CreatedReason is the default pause reason for jobs created in a paused state.
const CreatedReason = "Created paused, awaiting operator approval."

// CreatedNotice is the notice shown when a job is created in a paused state.
const CreatedNotice = "Created PAUSED. Resume to schedule, or explicitly run now."

// Created returns the normalized pause reason when paused is true, or an error if a reason is set when paused is false.
func Created(paused bool, reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	switch {
	case !paused && reason != "":
		return "", errors.New("Cannot specify a pause reason unless paused is true.")
	case !paused:
		return "", nil
	case reason == "":
		return CreatedReason, nil
	}
	return reason, nil
}

// Due reports whether a timed pause has reached its resume timestamp at now.
func Due(until, now time.Time) bool {
	return !until.IsZero() && !until.After(now)
}

// Keeps reports whether a recurring job resumed at now should preserve an already-past NextRunAt for misfire handling.
func Keeps(recurring bool, held, now time.Time) bool {
	return recurring && !held.IsZero() && !held.After(now)
}

// Pinned reports whether a job explicitly specifies a provider or model instead of tracking the main model.
func Pinned(provider, model string) bool {
	return strings.TrimSpace(provider) != "" || strings.TrimSpace(model) != ""
}

// Pin computes the resulting provider and model when pinning or unpinning a job.
// Explicit overrides take precedence, unpinning clears both, and pinning without an override captures the main model.
func Pin(pinned, named bool, provider, model, mainProvider, mainModel string) (string, string, error) {
	switch {
	case named:
		return provider, model, nil
	case !pinned:
		return "", "", nil
	case Pinned(provider, model):
		return provider, model, nil
	case strings.TrimSpace(mainModel) == "":
		return "", "", errors.New("Cannot pin job without a main model. Select a model with /model or set the job's model.")
	}
	return strings.ToLower(strings.TrimSpace(mainProvider)), strings.TrimSpace(mainModel), nil
}

// Effective returns the provider and model a job runs on, falling back to the main model when unpinned.
func Effective(provider, model, mainProvider, mainModel string) (string, string) {
	if Pinned(provider, model) {
		return provider, model
	}
	return mainProvider, mainModel
}
