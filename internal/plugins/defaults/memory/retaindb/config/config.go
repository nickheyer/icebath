package config

import memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"

const (
	Key     = memoryconfig.Key + ".retaindb"
	APIKey  = Key + ".api_key"
	BaseURL = Key + ".base_url"
	// Project under which memories are stored; defaults to icebath-<profile> when empty.
	Project = Key + ".project"
	// User and agent identifiers sent to RetainDB.
	User  = Key + ".user_id"
	Agent = Key + ".agent_id"
)

// DefaultBaseURL is the hosted RetainDB API endpoint.
const DefaultBaseURL = "https://api.retaindb.com"
