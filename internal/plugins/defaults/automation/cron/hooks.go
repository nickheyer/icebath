package cron

import (
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
)

// registerHooks registers cron hook sites so hooks configuration and diagnostics know where they fire.
func registerHooks(registry *hooks.Registry) {
	registry.Register(hooks.Sites(server.Fires))
}
