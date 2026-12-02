// Package tools keeps the evidence that the code sessions change was checked: the checks their commands run, the files their writes land
// in, and the nudge that sends the agent back to check before it finishes a turn that changed code. It runs the recipe of a project too,
// for the tool that has the agent verify it and for the service the app and the command line verify it through
package tools

import (
	"cmp"
	"context"
	"path/filepath"

	"github.com/rs/zerolog/log"

	verifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

type registrant struct {
	tools  *tools.Registry
	ledger *Ledger
	// Terminal the steps of a run go on, whose backend says whether the tool is offered
	terminal *terminal.Terminal
}

// Registers the ledger and the tool that runs a project's recipe, the session stores and the runner telling a chat app's sessions apart
// and the stores telling the person of a ledger file set aside: the ledger, which every run records into
func Register(registry *tools.Registry, host *terminal.Terminal, stores *sessions.Registry, runs *runner.Registry) *Ledger {
	r := &registrant{tools: registry, ledger: newLedger(stores, runs, host), terminal: host}
	registry.Register(r)
	return r.ledger
}

func (r *registrant) Tools() []tools.Def { return []tools.Def{r.project()} }

func (r *registrant) Close() error { return r.ledger.Close() }

// A foreground command finished: recorded when it checks the session's workspace
func (r *registrant) Verified(env *tools.Env, run tools.Run) *tools.Evidence {
	if env == nil || !r.ledger.Enabled(env.Config, env.Platform) {
		return nil
	}
	e, err := r.ledger.recordRun(context.Background(), env.Config, run)
	if err != nil {
		log.Debug().Err(err).Msg("verification evidence recording failed")
		return nil
	}
	if e == nil {
		return nil
	}
	return &tools.Evidence{Status: e.Status, Kind: e.Kind, Scope: e.Scope, Canonical: e.Canonical}
}

// The turn is about to end having changed files: the nudge when they lack fresh passing evidence
func (r *registrant) Unverified(env *tools.Env, session string, changed []string) string {
	if env == nil || !r.ledger.Enabled(env.Config, env.Platform) {
		return ""
	}
	nudge, err := r.ledger.nudge(context.Background(), env.Config, session, changed, r.offered(env))
	if err != nil {
		log.Debug().Err(err).Msg("verification stop-loop check failed")
		return ""
	}
	return nudge
}

// Most times a turn may be sent back by the hooks that check its work, never below zero
func (r *registrant) Nudges(env *tools.Env) int {
	if env == nil || env.Config == nil {
		return 0
	}
	return max(env.Config.GetInt(verifyconfig.MaxNudges), 0)
}

// Most times a turn is sent back to check the files it changed, as Check reminders says, never below zero
func (r *registrant) Rechecks(env *tools.Env) int {
	if env == nil || env.Config == nil {
		return 0
	}
	return max(env.Config.GetInt(verifyconfig.StopNudges), 0)
}

// A call returned: the files a write landed in make the evidence of their workspace stale
func (r *registrant) Finished(call *tools.Call, result string) {
	env := call.Env
	if env == nil || !r.ledger.Enabled(env.Config, env.Platform) {
		return
	}
	def, ok := r.tools.Def(call.Name)
	if !ok {
		return
	}
	var paths, dirs []string
	for _, path := range tools.Landed(def, call, result) {
		if !filepath.IsAbs(path) && env.Cwd != "" {
			path = filepath.Join(env.Cwd, path)
		}
		paths = append(paths, fsx.Written(path))
		dirs = append(dirs, filepath.Dir(fsx.Written(path)))
	}
	if len(paths) == 0 {
		return
	}
	dir := ""
	for _, parent := range dirs {
		if _, ok := tools.ProjectOf(parent); ok {
			dir = parent
			break
		}
	}
	dir = cmp.Or(dir, cmp.Or(env.Cwd, dirs[0]))
	if err := r.ledger.edited(context.Background(), env.Config, call.SessionID, dir, paths); err != nil {
		log.Debug().Err(err).Msg("verification stale marker failed")
	}
}

// The tool that verifies a project and the options of the check the agent is sent back to make, under one heading after the file tools
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: verifyconfig.Group, Sections: []string{verifyconfig.Key}, Order: 15}}
}
