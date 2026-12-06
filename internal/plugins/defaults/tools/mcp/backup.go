package mcp

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/events"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// The tokens the MCP servers of the profile signed in with, the servers installed from their sources, which are fetched again, and the
// subscriptions to events of the servers with the approvals for good their person gave
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "mcp-tokens", Kind: backup.Secret, Title: "MCP sign-ins"},
		{Path: "mcp-installs", Kind: backup.Never},
		{Path: events.File, Kind: backup.State, Title: "MCP event subscriptions"},
	}
}
