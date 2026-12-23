package config

import memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"

const (
	Key = memoryconfig.Key + ".byterover"
	// APIKey is the ByteRover cloud API key for syncing the knowledge tree. When empty, data stays local.
	APIKey = Key + ".api_key"
	// AutoExtract enables automatic curation of completed exchanges, agent notes, and pre-compaction messages.
	AutoExtract = Key + ".auto_extract"
)
