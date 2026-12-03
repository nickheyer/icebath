package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: memoryconfig.Key,
		Title:  "RetainDB",
		About:  "Hosted memory that recalls by meaning and keeps files",
		Order:  20,
		Settings: []config.Setting{
			{Key: APIKey, Title: "API key", About: "Your RetainDB API key.", Help: "Get one at retaindb.com.", Default: "",
				Env: []string{"RETAINDB_API_KEY"}, Secret: true},
			{Key: Project, Title: "Project", About: "Project the memories are kept under.",
				Help: "Empty uses icebath- and the profile's name.", Default: "", Empty: true, Env: []string{"RETAINDB_PROJECT"}},
			{Key: User, Title: "User", About: "Whose memories they are.", Default: "default", Advanced: true},
			{Key: Agent, Title: "Agent", About: "The agent's own name in RetainDB.", Default: "icebath", Advanced: true},
			{Key: BaseURL, Title: "Address", About: "Address of the RetainDB API.", Default: DefaultBaseURL, Env: []string{"RETAINDB_BASE_URL"},
				Starts: []string{"https://", "http://"}, Advanced: true},
		},
	}})
}
