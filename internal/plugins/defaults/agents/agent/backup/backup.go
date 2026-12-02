package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func Register(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the agent keeps of the profile: who it is, its plans, the trees of the subagents it spawned and the traces of its mixtures of
// models, and the background tasks of every profile and the messages its chats put aside in each session; the sign-ins it waits on are of
// the moment
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "SOUL.md", Kind: backup.State, Title: "Personality"},
		{Path: "plans", Title: "Plans"},
		{Path: "spawn-trees", Title: "Trees of subagents"},
		{Path: "moa_traces", Title: "Traces of mixtures"},
		{Path: "login-waits.json", Kind: backup.Never},
		{Path: "delegations.json", Shared: true, Kind: backup.State, Title: "Background tasks"},
		{Path: "stash", Shared: true, Title: "Messages put aside"},
	}
}
