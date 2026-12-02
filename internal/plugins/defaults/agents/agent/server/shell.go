package server

import (
	"context"
	"errors"
	"time"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// The folder of the session is gone from this computer, so a command meant to run in it can't
var errFolderGone = errors.New("The folder of this session is gone.")

// Folder of the session's work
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

// Runs a command for the session where its commands run, on the backend its profile sets, such as a container or a machine over ssh: in the
// session's folder there, with what that backend gives the session's commands, for the timeout at most. What it printed comes back with
// the profile's secrets taken out
func (a *Agent) sessionCommand(ctx context.Context, r *run, command string, timeout time.Duration) (*terminal.Result, error) {
	if a.terminal == nil {
		return nil, errors.New("Commands can't run, because no place to run them is set up.")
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
	vars := tools.SessionVars(&tools.Call{SessionID: r.sessionID(), Env: &tools.Env{Config: settings}})
	result, err := lease.Env.Execute(ctx, command, terminal.Exec{Cwd: lease.Folder(dir), Timeout: timeout, Env: vars})
	if err != nil {
		return nil, err
	}
	result.Output = terminal.Redact(settings, result.Output, command, false)
	return result, nil
}
