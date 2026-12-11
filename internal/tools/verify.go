package tools

import (
	"context"
	"strings"
)

// Run represents a foreground command execution reported to Verifier registrants.
type Run struct {
	Command string
	// Working directory where the command ran.
	Cwd     string
	Session string
	Code    int
	// Model-visible output with secrets redacted.
	Output string
	// Exit codes from the final pipeline commands, if reported by the shell.
	Pipeline []int
}

// Evidence records verification results from a command execution for model feedback.
type Evidence struct {
	// "passed" or "failed"
	Status string `json:"status"`
	// Check category, e.g. "test", "lint", "build", or "verify".
	Kind string `json:"kind"`
	// "full" or "targeted" (for subset checks).
	Scope string `json:"scope"`
	// Project command that was run.
	Canonical string `json:"canonical_command"`
}

// Verifier tracks command verification evidence and checks whether code edits require verification before a turn ends.
type Verifier interface {
	// Verified records run if it verifies the session workspace and returns its Evidence, or nil otherwise.
	Verified(env *Env, run Run) *Evidence
	// Unverified returns a follow-up prompt requiring verification of changed files before ending, or "" if satisfied.
	Unverified(env *Env, session string, changed []string) string
	// Nudges returns the maximum continuation prompts allowed per turn.
	Nudges(env *Env) int
	// Rechecks returns the maximum verification re-prompts allowed before Continuer hooks run.
	Rechecks(env *Env) int
}

// Rechecks returns the configured recheck limit from the first registered Verifier, or 0 if none is registered.
func (r *Registry) Rechecks(env *Env) int {
	for _, registrant := range r.registrants {
		if verifier, ok := registrant.(Verifier); ok {
			return max(verifier.Rechecks(env), 0)
		}
	}
	return 0
}

// Verified passes run to the first Verifier that recognizes it and returns its Evidence, or nil. A hosted agent's commands, paths and
// output are its own, so nothing about them is recorded on this computer.
func (r *Registry) Verified(env *Env, run Run) *Evidence {
	if env.Hosted() {
		return nil
	}
	for _, registrant := range r.registrants {
		if verifier, ok := registrant.(Verifier); ok {
			if evidence := verifier.Verified(env, run); evidence != nil {
				return evidence
			}
		}
	}
	return nil
}

// Unverified returns the first non-empty verification prompt from registered Verifiers for changed files. A hosted agent records no
// verification evidence on this computer, so it is never asked for any.
func (r *Registry) Unverified(env *Env, session string, changed []string) string {
	if env.Hosted() {
		return ""
	}
	for _, registrant := range r.registrants {
		if verifier, ok := registrant.(Verifier); ok {
			if message := verifier.Unverified(env, session, changed); message != "" {
				return message
			}
		}
	}
	return ""
}

// Ending describes a turn that is about to complete for Continuer and Holder checks.
type Ending struct {
	Session  string
	Platform string
	Model    string
	// True if the session is running in a code project under coding posture.
	Coding bool
	// Number of continuation prompts already issued in this turn.
	Attempt int
	// Final assistant response text.
	Final string
	// Sorted paths modified during this turn.
	Changed []string
	// Deduplicated data-use restrictions accumulated during this turn.
	DataUse []string
}

// Continuer is consulted after verification passes to determine whether a code-editing turn should continue (e.g., pre_verify hooks).
type Continuer interface {
	Continue(ctx context.Context, env *Env, ending Ending) string
}

// Continue queries registered Continuers across the root registry and nested registries up to the Verifier.Nudges limit,
// returning the first non-empty continuation prompt or "".
func (r *Registry) Continue(ctx context.Context, env *Env, ending Ending) string {
	every := r.root().flat(nil)
	for _, registrant := range every {
		if verifier, ok := registrant.(Verifier); ok {
			if ending.Attempt >= verifier.Nudges(env) {
				return ""
			}
			break
		}
	}
	for _, registrant := range every {
		if continuer, ok := registrant.(Continuer); ok {
			if message := continuer.Continue(ctx, env, ending); message != "" {
				return message
			}
		}
	}
	return ""
}

// flat flattens r and nested registries into a single registration-ordered slice.
func (r *Registry) flat(into []Registrant) []Registrant {
	for _, registrant := range r.registrants {
		if nested, ok := registrant.(*Registry); ok {
			into = nested.flat(into)
			continue
		}
		into = append(into, registrant)
	}
	return into
}

// Holder prevents a turn from ending until session-specific obligations complete (e.g., returning a kanban task).
type Holder interface {
	Hold(ctx context.Context, env *Env, ending Ending) string
}

// Hold returns the first non-empty prompt from registered Holders, or "" if the turn may finish.
func (r *Registry) Hold(ctx context.Context, env *Env, ending Ending) string {
	for _, registrant := range r.registrants {
		if holder, ok := registrant.(Holder); ok {
			if message := holder.Hold(ctx, env, ending); message != "" {
				return message
			}
		}
	}
	return ""
}

// Reminder appends context-specific instructions to low-step-budget notices.
type Reminder interface {
	Remind(ctx context.Context, env *Env, used, limit int) string
}

// Remind joins non-empty reminders from all registered Reminders, prefixed with spaces.
func (r *Registry) Remind(ctx context.Context, env *Env, used, limit int) string {
	var out strings.Builder
	for _, registrant := range r.registrants {
		if reminder, ok := registrant.(Reminder); ok {
			if words := strings.TrimSpace(reminder.Remind(ctx, env, used, limit)); words != "" {
				out.WriteString(" " + words)
			}
		}
	}
	return out.String()
}

// Warner supplies a default step-budget warning threshold fraction in (0, 1] when none is configured.
type Warner interface {
	Warns(ctx context.Context, env *Env) float64
}

// Warns returns the highest step-budget warning fraction requested by any registered Warner, or 0 if none applies.
func (r *Registry) Warns(ctx context.Context, env *Env) float64 {
	most := 0.0
	for _, registrant := range r.registrants {
		if warner, ok := registrant.(Warner); ok {
			most = max(most, warner.Warns(ctx, env))
		}
	}
	return most
}
