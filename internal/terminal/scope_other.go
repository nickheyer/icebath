//go:build !linux

package terminal

import (
	"os/exec"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// scopes is a no-op stub outside Linux, where systemd user scopes are not used.
type scopes struct{}

func newScopes() *scopes { return &scopes{} }

func (r *Jobs) scope(_ *config.Config, _ *Job, command Command, _, _ string) Command { return command }

func stopUnit(string) bool { return true }

// Scoped reports whether pid still belongs to a session launched by this process.
// Dedicated systemd scopes are only used on Linux.
func (t *Terminal) Scoped(pid int) bool { return inLed(pid) }

// lostBus does nothing outside Linux, where no spawn runs in a systemd scope.
func (*scopes) lostBus(string) {}

// foregroundScopes is empty outside Linux, where foreground commands are not scoped.
type foregroundScopes struct{}

// ForegroundScope leaves cmd unwrapped outside Linux.
func (t *Terminal) ForegroundScope(*exec.Cmd) string { return "" }

func (t *Terminal) stopForegroundScopes() {}

// sweepScopes does nothing outside Linux, where no foreground scope is issued for a later process to sweep.
func (t *Terminal) sweepScopes() {}

func stopUnitAsync(string, string) {}
