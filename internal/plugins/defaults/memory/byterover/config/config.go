package config

import memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"

const (
	Key = memoryconfig.Key + ".byterover"
	// Key of the ByteRover cloud, for syncing the knowledge tree; none keeps it on this machine
	APIKey = Key + ".api_key"
	// Each finished exchange, each note of the agent and the session's messages before a compaction are curated into the tree
	AutoExtract = Key + ".auto_extract"
)
