package config

import memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"

const (
	Key     = memoryconfig.Key + ".retaindb"
	APIKey  = Key + ".api_key"
	BaseURL = Key + ".base_url"
	// Project the memories are kept under, icebath-<profile> when empty
	Project = Key + ".project"
	// Who the memories are of, and the agent's own name there
	User  = Key + ".user_id"
	Agent = Key + ".agent_id"
)

// Endpoint of the hosted service
const DefaultBaseURL = "https://api.retaindb.com"
