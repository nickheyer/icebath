// Package tools tracks verification evidence for session code changes and runs project verification recipes.
package tools

import (
	"cmp"
	"context"
	"path/filepath"

	"github.com/rs/zerolog/log"

	verifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/verify/config"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type registrant struct {
	tools  *tools.Registry
	ledger *Ledger
	// terminal runs verification steps and determines whether local execution is supported.
	terminal *terminal.Terminal
}

// Register registers the verification tool and returns the evidence ledger.
func Register(registry *tools.Registry, host *terminal.Terminal, stores *sessions.Registry, runs *runner.Registry) *Ledger {
	r := &registrant{tools: registry, ledger: newLedger(stores, runs, host), terminal: host}
	registry.Register(r)
	return r.ledger
}

func (r *registrant) Tools() []tools.Def { return []tools.Def{r.project()} }

func (r *registrant) Close() error { return r.ledger.Close() }

// Verified records foreground check runs for the session's workspace.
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

// Unverified returns a verification reminder if changed files lack fresh passing evidence.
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

// Nudges returns the maximum number of verification nudges allowed per turn (>= 0).
func (r *registrant) Nudges(env *tools.Env) int {
	if env == nil || env.Config == nil {
		return 0
	}
	return max(env.Config.GetInt(verifyconfig.MaxNudges), 0)
}

// Rechecks returns the maximum number of stop-loop verification nudges (>= 0).
func (r *registrant) Rechecks(env *tools.Env) int {
	if env == nil || env.Config == nil {
		return 0
	}
	return max(env.Config.GetInt(verifyconfig.StopNudges), 0)
}

// Finished marks workspace verification evidence stale after file-modifying tool calls.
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

// Groups exposes the Verify tool group and its configuration section.
func (r *registrant) Groups() []tools.Group {
	return []tools.Group{{Title: verifyconfig.Group, Sections: []string{verifyconfig.Key}, Order: 15}}
}
