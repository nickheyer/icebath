package config

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
)

func Register(cfg *config.Config) {
	// What a RetainDB key looks like.
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `retaindb_[A-Za-z0-9]{10,}`},
	}})
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: memoryconfig.Key,
		Title:  "RetainDB",
		About:  "Hosted memory with semantic search and file storage",
		Order:  20,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your RetainDB API key.", Help: "Get a key at retaindb.com.", Default: "",
				Env: []string{"RETAINDB_API_KEY"}, Secret: true},
			{Key: Project, Title: "Project", About: "Project for stored memories.",
				Help: "Leave empty to use icebath- followed by the profile name.", Default: "", Empty: true, Env: []string{"RETAINDB_PROJECT"}},
			{Key: User, Title: "User", About: "User ID for stored memories.", Default: "default", Advanced: true},
			{Key: Agent, Title: "Agent", About: "Agent name in RetainDB.", Default: "icebath", Advanced: true},
			{Key: BaseURL, Title: "Address", About: "RetainDB API base URL.", Default: DefaultBaseURL, Env: []string{"RETAINDB_BASE_URL"},
				Starts: []string{"https://", "http://"}, Private: true, Advanced: true},
		},
	}})
}
