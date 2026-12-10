package tools

import (
	"context"
	"strings"
)

// One command a session ran in the foreground, as the terminal hands it to the registrants that keep verification evidence
type Run struct {
	Command string
	// Folder it ran in
	Cwd     string
	Session string
	Code    int
	// Output as the model reads it, secrets masked
	Output string
	// Exit codes of the commands of its last pipeline in their order, when the shell reported them
	Pipeline []int
}

// What a check a session ran proved, as the result of its command tells the model
type Evidence struct {
	// passed or failed
	Status string `json:"status"`
	// What kind of check it was, such as test, lint, build or verify
	Kind string `json:"kind"`
	// full, or targeted for a check of some files or tests alone
	Scope string `json:"scope"`
	// The project's own command it ran
	Canonical string `json:"canonical_command"`
}

// Registrant that keeps evidence that the code a session changes was checked: told of each command it runs in the foreground, and asked
// before a turn that changed files ends whether the agent must check them first
type Verifier interface {
	// Records the run when it checks the session's workspace, giving what it proved. nil for a run that checks nothing
	Verified(env *Env, run Run) *Evidence
	// Message that sends the agent back to check the files the turn changed before it finishes, empty when nothing is due
	Unverified(env *Env, session string, changed []string) string
	// Most times the registrants that keep a turn going may send the agent back in one turn
	Nudges(env *Env) int
	// Most times one turn is sent back to check the files it changed before the registrants that keep it going have their say
	Rechecks(env *Env) int
}

// Most times one turn is sent back to check the files it changed, as the first registrant that keeps verification evidence says; none
// where none does
func (r *Registry) Rechecks(env *Env) int {
	for _, registrant := range r.registrants {
		if verifier, ok := registrant.(Verifier); ok {
			return max(verifier.Rechecks(env), 0)
		}
	}
	return 0
}

// What the first registrant that keeps verification evidence made of the run, nil when none recorded it
func (r *Registry) Verified(env *Env, run Run) *Evidence {
	for _, registrant := range r.registrants {
		if verifier, ok := registrant.(Verifier); ok {
			if evidence := verifier.Verified(env, run); evidence != nil {
				return evidence
			}
		}
	}
	return nil
}

// Message of the first registrant that keeps verification evidence sending the agent back to check the files the turn changed, empty when
// none has one
func (r *Registry) Unverified(env *Env, session string, changed []string) string {
	for _, registrant := range r.registrants {
		if verifier, ok := registrant.(Verifier); ok {
			if message := verifier.Unverified(env, session, changed); message != "" {
				return message
			}
		}
	}
	return ""
}

// What a turn is about to end with, for the registrants that may keep it going
type Ending struct {
	Session  string
	Platform string
	Model    string
	// The session works on code, in a project the coding posture applies to
	Coding bool
	// Times the registrants kept this turn going so far
	Attempt int
	// The answer the turn is about to end with
	Final string
	// Files the turn's writes landed in, sorted
	Changed []string
	// Data use limits of the content the turn's model read, which the answer may carry
	DataUse []string
}

// Registrant that may send the agent back once more before a turn that changed code ends, after the verification evidence said nothing
// was due, such as the pre_verify hooks: the message the agent is sent back with, empty to let the turn end
type Continuer interface {
	Continue(ctx context.Context, env *Env, ending Ending) string
}

// Message of the first registrant of the host that keeps the turn going, empty when none does or the turn was kept going as often as the
// first registrant that keeps verification evidence allows: the host's own pre_verify hooks and the plugins' registrants in the registry
// nested in it are asked alike, whichever of the two the agent holds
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

// Registrants of the registry with those of the registries nested in it in their place, in the order they were registered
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

// Registrant that holds a session's turn open until the session did what its work owes, such as a board worker that must hand its task
// back: asked before every turn of a session ends, the message the agent is sent back with, empty to let the turn end
type Holder interface {
	Hold(ctx context.Context, env *Env, ending Ending) string
}

// Message of the first registrant that holds the turn open, empty when none does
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

// Registrant that adds to the notice the agent is given as the steps of one reply run low, such as how a board worker hands its task
// back: the words added, empty for none
type Reminder interface {
	Remind(ctx context.Context, env *Env, used, limit int) string
}

// What every registrant that adds to the notice of steps running low adds, each after a space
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

// Registrant whose sessions are given the notice of steps running low at a share of their steps when no setting of theirs says when,
// such as a board worker, which nobody is there to tell: the share, between zero and one, zero for a session it does not speak for
type Warner interface {
	Warns(ctx context.Context, env *Env) float64
}

// Highest share of its steps at which a registrant has the session given the notice of steps running low, zero when none asks for it
func (r *Registry) Warns(ctx context.Context, env *Env) float64 {
	most := 0.0
	for _, registrant := range r.registrants {
		if warner, ok := registrant.(Warner); ok {
			most = max(most, warner.Warns(ctx, env))
		}
	}
	return most
}
