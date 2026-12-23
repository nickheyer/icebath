package server

import (
	"context"
	"errors"
	"maps"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// errFolderGone is returned when the session's local working directory does not exist.
var errFolderGone = errors.New("This session's folder is gone.")

// sessionDir returns the session's configured working directory.
func (a *Agent) sessionDir(ctx context.Context, r *run) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := store.Get(ctx, r.sessionID())
	if err != nil {
		return "", err
	}
	return session.GetDirectory(), nil
}

// sessionCommand executes command in the session's terminal backend directory and redacts secrets from output.
func (a *Agent) sessionCommand(ctx context.Context, r *run, command string, timeout time.Duration) (*terminal.Result, error) {
	return a.sessionCommandWith(ctx, r, command, timeout, nil)
}

// commandExtra prepares what one command needs in the environment it runs in: the variables to set, and what to remove once it ran.
type commandExtra func(terminal.Environment) (vars map[string]string, after func(), err error)

// sessionCommandWith runs command as sessionCommand does, with the variables extra returns for the environment it runs in set too, and
// extra's cleanup run after the command while the environment is still held.
func (a *Agent) sessionCommandWith(ctx context.Context, r *run, command string, timeout time.Duration, extra commandExtra) (*terminal.Result,
	error) {
	if a.terminal == nil {
		return nil, errors.New("Commands cannot run because no terminal backend is configured.")
	}
	dir, err := a.sessionDir(ctx, r)
	if err != nil {
		return nil, err
	}
	settings := a.settings(r)
	lease, err := a.terminal.Acquire(ctx, settings, r.sessionID(), dir)
	if err != nil {
		return nil, err
	}
	defer lease.Release()
	if dir != "" && !lease.Backend.Container && !lease.Backend.Remote && !fsx.IsDir(dir) {
		return nil, errFolderGone
	}
	vars := r.withSize(tools.SessionVars(&tools.Call{SessionID: r.sessionID(), Env: &tools.Env{Config: settings}}))
	if extra != nil {
		added, after, err := extra(lease.Env)
		if err != nil {
			return nil, err
		}
		if after != nil {
			defer after()
		}
		if vars == nil {
			vars = map[string]string{}
		}
		maps.Copy(vars, added)
	}
	result, err := lease.Env.Execute(ctx, command, terminal.Exec{Cwd: lease.Folder(dir), Timeout: timeout, Env: vars})
	if err != nil {
		return nil, err
	}
	result.Output = terminal.Redact(settings, result.Output, command, false)
	return result, nil
}
