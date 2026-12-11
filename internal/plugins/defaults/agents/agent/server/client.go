package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// clientKey is the session model-config key storing the frozen client environment.
const clientKey = sessions.ClientKey

// oneshotSource marks sessions created by one-shot CLI runs that linger for background work.
const oneshotSource = "oneshot"

// lingerRounds caps how many background-work cycles a one-shot session waits for.
const lingerRounds = 8

// remoteClientNote warns sessions started from a remote client that host-local PATH, programs, and example messages file are used.
const remoteClientNote = "⚠ This session uses the PATH, programs, and example messages file on the icebath host, not those in " +
	"your shell. Your shell environment is only used when connecting from that machine."

// storedClient extracts the frozen client environment from session model config, or returns nil.
func storedClient(session *sessionsv1.Session) *tools.Client {
	var recorded struct {
		Client *tools.Client `json:"_client"`
	}
	if session.GetModelConfig() == "" || json.Unmarshal([]byte(session.GetModelConfig()), &recorded) != nil {
		return nil
	}
	return recorded.Client
}

// shell returns the frozen client environment for the run.
func (r *run) shell() *tools.Client {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.client
}

// freeze captures the client's shell environment on the first message (local if matching host, otherwise remote).
// Existing sessions with messages or a frozen client keep theirs, while branches adopt the client from their first message.
// Pre-frozen clients still notify on message zero.
func (a *Agent) freeze(ctx context.Context, id string, variables map[string]string, host string) error {
	if len(variables) == 0 {
		return nil
	}
	r, err := a.run(id)
	if err != nil {
		return err
	}
	store, err := a.store()
	if err != nil {
		return err
	}
	session, err := store.Get(ctx, id)
	if err != nil {
		return err
	}
	if kept := r.shell(); kept != nil {
		// Notify on the first message for a client pre-frozen at session creation.
		if session.GetMessages() == 0 {
			a.greet(r, kept, session.GetDirectory())
		}
		return nil
	}
	if session.GetMessages() > 0 && session.GetRelation() != sessions.RelationBranch {
		return nil
	}
	local := sessions.OnThisMachine(ctx, host)
	settings := a.settings(r)
	client, err := tools.FreezeClient(variables, local, settings.GetStringSlice(terminalconfig.ClientEnvPassthrough))
	if err != nil {
		return connect.NewError(connect.CodeInvalidArgument, err.Error())
	}
	if err := store.Update(ctx, id, sessions.Change{ModelConfig: map[string]any{clientKey: client}}); err != nil {
		return err
	}
	r.mu.Lock()
	if r.client != nil {
		r.mu.Unlock()
		return nil
	}
	r.client = client
	r.mu.Unlock()
	a.greet(r, client, session.GetDirectory())
	return nil
}

// greet notifies the session once about remote client limitations or ignored project plugins.
func (a *Agent) greet(r *run, client *tools.Client, directory string) {
	r.mu.Lock()
	greeted := r.greeted
	r.mu.Unlock()
	if greeted {
		return
	}
	// Read the project folder before acquiring r.mu.
	note := remoteClientNote
	if client.Local {
		note = projectPlugins(a.settings(r), client, directory)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.greeted {
		return
	}
	r.greeted = true
	if note != "" {
		a.notify(r, note)
	}
}

// projectPlugins returns a warning if ICEBATH_ENABLE_PROJECT_PLUGINS is set in a directory containing .icebath/plugins.
func projectPlugins(settings *config.Config, client *tools.Client, directory string) string {
	value, _ := client.Lookup(settings, "ICEBATH_ENABLE_PROJECT_PLUGINS")
	if !config.Yes(value) {
		return ""
	}
	folder := filepath.Join(directory, ".icebath", "plugins")
	if entries, err := os.ReadDir(folder); err != nil || len(entries) == 0 {
		return ""
	}
	return "⚠ The plugins in " + folder + " are not loaded because icebath never loads plugins from a project folder. " +
		"ICEBATH_ENABLE_PROJECT_PLUGINS has no effect here."
}

// lingering tracks the wait deadline, round count, and completion state for one-shot background work.
type lingering struct {
	deadline time.Time
	rounds   int
	done     bool
}

// querySource marks sessions a single query from the command line is running in.
const querySource = "cli"

// due reports whether the session should wait for background tools again: a one-shot session, or any session a single query from
// the command line is running in, which ends with its command. Requires r.mu.
func (w *lingering) due(r *run) bool {
	single := r.finite.Load() && (r.surface == querySource || r.surface == oneshotSource)
	return (r.oneshot || single) && !w.done
}

// linger waits within the remaining budget for background work to notify the session, stopping when work outlives the deadline,
// nothing arrives, or rounds are exhausted.
func (a *Agent) linger(r *run, w *lingering) bool {
	settings := a.settings(r)
	if w.deadline.IsZero() {
		w.deadline = time.Now().Add(max(settings.GetDuration(terminalconfig.OneshotWait), 0))
	}
	w.rounds++
	ctx, stop := context.WithCancel(a.ctx)
	defer stop()
	r.mu.Lock()
	r.stop = stop
	r.mu.Unlock()
	_, running := a.tools.Linger(ctx, &tools.Env{Config: settings, OneShot: true, Client: r.shell()}, r.sessionID(), w.deadline)
	r.mu.Lock()
	delivered := len(r.queue) > 0
	r.mu.Unlock()
	w.done = running || !delivered || w.rounds >= lingerRounds || ctx.Err() != nil
	return delivered
}
