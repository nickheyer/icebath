//go:build !linux

package terminal

import "github.com/nickheyer/icebath/v2/internal/config"

// scopes is a no-op stub outside Linux, where systemd user scopes are not used.
type scopes struct{}

func newScopes() *scopes { return &scopes{} }

func (r *Jobs) scope(_ *config.Config, _ *Job, command Command, _, _ string) Command { return command }

func stopUnit(string) bool { return true }
