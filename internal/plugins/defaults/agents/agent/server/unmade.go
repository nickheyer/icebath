package server

import (
	"context"
	"os"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/footer"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Hears of every call that returned, to keep the edits of files that failed in the turn running and to clear those a later edit of the
// same file made good: a tool counts whose definition says its calls write the paths they name, as the file tools' write_file and patch
// do. The reply the turn ends with is footed with those left
type unmaking struct {
	a *Agent
}

func (unmaking) Tools() []tools.Def { return nil }

// A record of no failed edits, which a turn starts with
func unmadeAnew() *footer.Record {
	return &footer.Record{}
}

// Keeps the failure of an edit of each path a call named, the first of each file standing, or clears the failures of the files an edit made
// good: the files its result says it wrote, otherwise the paths it named. A call failed that wrote nothing and whose result is an error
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

// Puts the footer of the turn's failed edits under the reply the turn ends with, where Report failed edits is on and an edit failed and
// was never made good, by a later edit of the file or by its change on disk: the user and a chat app read it under the reply, the
// model is sent its own words alone, and the hooks after the turn hear the reply as the user was shown it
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
	// The files are looked at on disk outside the run's lock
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

// A reply footed with the edits of its turn that failed and were never made good
type Footed struct {
	// Profile of the session
	Profile string
	// Files whose edits failed
	Files int
}

// Hands over what hears of each reply footed with failed edits, such as what measures the agent
func (a *Agent) Footing(tell func(Footed)) {
	a.hearing.mu.Lock()
	defer a.hearing.mu.Unlock()
	a.hearing.footed = tell
}
