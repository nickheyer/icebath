package agent

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
)

type kept struct{}

func registerBackup(registry *backup.Registry) {
	registry.Register(kept{})
}

// What the agent keeps of the profile: who it is, its plans, the trees of the subagents it spawned and the traces of its mixtures of
// models, and the messages its chats put aside in each session. The background tasks of every profile are rows of the session store,
// which its own backup keeps. The sign-ins it waits on are of the moment
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "SOUL.md", Kind: backup.State, Title: "Personality"},
		{Path: "plans", Title: "Plans"},
		{Path: "spawn-trees", Title: "Subagent trees"},
		{Path: "moa_traces", Title: "Traces of mixtures"},
		{Path: "login-waits.json", Kind: backup.Never},
		{Path: "stash", Shared: true, Title: "Stashed messages"},
	}
}
