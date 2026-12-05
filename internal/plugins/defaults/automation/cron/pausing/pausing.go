package pausing

import (
	"errors"
	"strings"
	"time"
)

// Reason a job made paused carries when none is given, alpha's words
const CreatedReason = "Created paused, awaiting operator approval."

// What a job is told on being made paused, alpha's words
const CreatedNotice = "Created PAUSED. Resume to schedule, or explicitly run now."

// The reason a job is made paused with: the one given, otherwise alpha's. Empty for a job not made paused. A reason without paused is
// refused, as alpha refuses it
func Created(paused bool, reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	switch {
	case !paused && reason != "":
		return "", errors.New("A reason for the pause needs the job made paused. Set paused too, or leave the reason out.")
	case !paused:
		return "", nil
	case reason == "":
		return CreatedReason, nil
	}
	return reason, nil
}

// Whether a job paused until the moment given resumes at now: one with a time to resume whose time came
func Due(until, now time.Time) bool {
	return !until.IsZero() && !until.After(now)
}

// Whether a job resumed at now keeps the next run it had as due, alpha's rule: a recurring job whose next run came while it was paused
// keeps it, so the next look fires it late or skips it as its misfire rule says. Any other job takes its schedule's next run from now
func Keeps(recurring bool, held, now time.Time) bool {
	return recurring && !held.IsZero() && !held.After(now)
}

// Whether a job is pinned to a model: it names its own provider or model, so it runs on them whatever the main model becomes
func Pinned(provider, model string) bool {
	return strings.TrimSpace(provider) != "" || strings.TrimSpace(model) != ""
}

// The provider and model of a job after a pin, alpha's rule: a model named with the pin wins. Pinned keeps the job's own, or takes the
// main model and its provider when it names none. Unpinned clears both, so the job follows the main model. A pin with no main model to
// take is refused
func Pin(pinned, named bool, provider, model, mainProvider, mainModel string) (string, string, error) {
	switch {
	case named:
		return provider, model, nil
	case !pinned:
		return "", "", nil
	case Pinned(provider, model):
		return provider, model, nil
	case strings.TrimSpace(mainModel) == "":
		return "", "", errors.New("The job can't be pinned because there is no main model. Pick a main model with /model, or set the job's model.")
	}
	return strings.ToLower(strings.TrimSpace(mainProvider)), strings.TrimSpace(mainModel), nil
}

// The provider and model a job runs on: its own when pinned, otherwise the main model's
func Effective(provider, model, mainProvider, mainModel string) (string, string) {
	if Pinned(provider, model) {
		return provider, model
	}
	return mainProvider, mainModel
}
