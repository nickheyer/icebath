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

// Keeps declares backup items for MCP OAuth tokens, event subscriptions, and excluded server installs.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "mcp-tokens", Kind: backup.Secret, Title: "MCP sign-ins"},
		{Path: "mcp-installs", Kind: backup.Never},
		{Path: events.File, Kind: backup.State, Title: "MCP event subscriptions"},
	}
}
