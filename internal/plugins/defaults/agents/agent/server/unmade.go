package server

import (
	"context"
	"os"
	"strings"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/footer"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// unmaking hooks into finished file-writing tool calls to track unresolved failed edits per turn.
type unmaking struct {
	a *Agent
}

func (unmaking) Tools() []tools.Def { return nil }

// unmadeAnew returns an empty failed-edit tracker for a new turn.
func unmadeAnew() *footer.Record {
	return &footer.Record{}
}

// Finished records failed file writes (keeping the first failure per path) and clears paths succeeded by a later write.
func (u unmaking) Finished(call *tools.Call, result string) {
	a := u.a
	a.mu.Lock()
	r := a.runs[call.SessionID]
	a.mu.Unlock()
	def, ok := a.tools.Def(call.Name)
	if r == nil || !ok || def.Paths == nil || call.Args == nil {
		return
	}
	targets, writes := def.Paths(call.Env, call.Args)
	if !writes || len(targets) == 0 {
		return
	}
	folder := ""
	if call.Env != nil {
		folder = call.Env.Cwd
	}
	home, _ := os.UserHomeDir()
	landed := tools.Landed(def, call, result)
	if len(landed) == 0 && tools.Failed(result) {
		preview := footer.Preview(result)
		failures := make([]footer.Failure, len(targets))
		for i, path := range targets {
			identity := footer.Identity(path, folder, home)
			failures[i] = footer.Failure{Tool: call.Name, Preview: preview, Identity: identity, Stat: footer.StatOf(identity)}
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.unmade != nil {
			for i, path := range targets {
				r.unmade.Failed(path, failures[i])
			}
		}
		return
	}
	made := targets
	if len(landed) > 0 {
		made = landed
	}
	identities := make([]string, len(made))
	for i, path := range made {
		identities[i] = footer.Identity(path, folder, home)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unmade != nil {
		r.unmade.Landed(identities)
	}
}

// footed appends a failed-edits footer to the final user-visible reply when enabled and unresolved failures remain,
// keeping the original text in message.Sent for model replay.
func (a *Agent) footed(ctx context.Context, r *run, settings *config.Config, message *sessionsv1.Message) {
	if strings.TrimSpace(message.GetText()) == "" || !settings.GetBool(agentconfig.FailedEdits) {
		return
	}
	r.mu.Lock()
	var kept *footer.Record
	if r.unmade != nil && r.unmade.Len() > 0 {
		kept = &footer.Record{}
		for _, path := range r.unmade.Paths() {
			if failure, ok := r.unmade.Get(path); ok {
				kept.Failed(path, failure)
			}
		}
	}
	r.mu.Unlock()
	// Check disk state outside the run lock.
	var still *footer.Record
	if kept != nil {
		still = kept.Still(footer.StatOf)
	}
	text := footer.Text(still)
	if text == "" {
		return
	}
	if message.Sent == "" {
		message.Sent = message.Text
	}
	message.Text = strings.TrimRightFunc(message.Text, unicode.IsSpace) + "\n\n" + text
	if th := turningOf(ctx); th != nil {
		th.final = message.Text
	}
	a.hearing.mu.Lock()
	tell := a.hearing.footed
	a.hearing.mu.Unlock()
	if tell != nil {
		tell(Footed{Profile: r.profileName(), Files: still.Len()})
	}
}

// Footed reports a turn reply that had unresolved failed-edit footnotes appended.
type Footed struct {
	Profile string
	Files   int
}

// Footing registers a callback notified when a reply includes failed-edit footnotes.
func (a *Agent) Footing(tell func(Footed)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.footed = tell
}
