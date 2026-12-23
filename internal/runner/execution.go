package runner

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// Execution identifies the run that the code reading it runs inside: hooks, tools and plugins acting for an unattended run, such as a
// scheduled job. It is bound to the run's own reply and preparation, follows the run onto every goroutine that derives from them, and is
// never seen by another run, by a profile's other sessions, or by a delegated child turn, which the agent runs Outside the run.
type Execution struct {
	// Run is the run id and Attempt the ledger attempt id for this try of it.
	Run, Attempt string
	// Source and Origin identify what started the run (such as cron and a job id), and Title is its user-visible label.
	Source, Origin, Title string
	Profile               string
	// Occurrence is the scheduled instant the run serves, or zero for a run off the schedule (a manual or event run).
	Occurrence time.Time
	// Started is when the run began running after its claim, or zero while it waits for a slot.
	Started time.Time
	// Deliver lists the run's delivery targets as they stood when the run began, with All expanded to the home destinations it reached
	// then. It is a snapshot: an edit or removal of the job during the run does not change it.
	Deliver []string
	// Apps lists the chat apps those targets reach, lower-cased and once each in target order, from the same snapshot: a session target
	// counts as the chat app its session came from, and a target that is no chat app, such as local delivery, counts as none.
	Apps []string
}

// executionKey stores the *Run whose identity Executing reports.
type executionKey struct{}

// bound returns ctx carrying run as the execution it runs inside.
func bound(ctx context.Context, run *Run) context.Context {
	return context.WithValue(ctx, executionKey{}, run)
}

// Outside returns ctx with no run identity, for work that derives from a run's context but is not the run itself, such as a delegated
// subagent: Executing reports false under it.
func Outside(ctx context.Context) context.Context {
	if _, ok := Executing(ctx); !ok {
		return ctx
	}
	return context.WithValue(ctx, executionKey{}, (*Run)(nil))
}

// Executing returns the run that ctx runs inside, or false outside any unattended run.
func Executing(ctx context.Context) (Execution, bool) {
	run, ok := ctx.Value(executionKey{}).(*Run)
	if !ok || run == nil {
		return Execution{}, false
	}
	return run.execution(), true
}

// execution returns the run's identity now.
func (run *Run) execution() Execution {
	out := Execution{Run: run.ID, Source: run.Source, Origin: run.Origin, Title: run.Title, Profile: run.Profile, Occurrence: run.Occurrence,
		Deliver: slices.Clone(run.frozen), Apps: slices.Clone(run.apps)}
	run.mu.Lock()
	out.Attempt = run.try
	run.mu.Unlock()
	if run.host != nil {
		run.host.mu.Lock()
		if run.State != Waiting {
			out.Started = run.Started
		}
		run.host.mu.Unlock()
	}
	return out
}

// freeze records the run's delivery targets as they stand now, and the chat apps they reach, for Execution.Deliver and Execution.Apps.
func (r *Runner) freeze(run *Run) {
	cfg := r.Settings(run.Profile)
	addresses := append(Split(run.Deliver), Split(run.Promised)...)
	var out []string
	for _, address := range r.expand(cfg, addresses) {
		if !slices.Contains(out, address) {
			out = append(out, address)
		}
	}
	run.frozen, run.apps = out, r.apps(run.ctx, cfg, out)
}

// apps returns the chat apps addresses reach, lower-cased and once each in address order. A session address reaches the chat app its
// session came from; an address whose target is no chat app (it has neither a home chat nor chat destinations) reaches none.
func (r *Runner) apps(ctx context.Context, cfg *config.Config, addresses []string) []string {
	chats := map[string]bool{}
	for _, target := range r.Targets(cfg) {
		if target.Home || target.Chat != nil {
			chats[strings.ToLower(target.Kind)] = true
		}
	}
	out := []string{}
	for _, address := range addresses {
		kind, rest, _ := strings.Cut(address, ":")
		if kind = strings.ToLower(strings.TrimSpace(kind)); kind == sessionTarget {
			kind = r.sessionApp(ctx, cfg, strings.TrimSpace(rest))
		}
		if chats[kind] && !slices.Contains(out, kind) {
			out = append(out, kind)
		}
	}
	return out
}

// sessionTarget is the target kind of an address that delivers into a session.
const sessionTarget = "session"

// sessionApp returns the lower-cased chat app session came from, or empty when it came from none or cannot be read.
func (r *Runner) sessionApp(ctx context.Context, cfg *config.Config, session string) string {
	if session == "" {
		return ""
	}
	store, err := r.Store(cfg)
	if err != nil {
		return ""
	}
	found, err := store.Get(ctx, session)
	if err != nil {
		return ""
	}
	return strings.ToLower(found.GetSource())
}
