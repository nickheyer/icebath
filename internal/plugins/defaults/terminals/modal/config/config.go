package config

import terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"

const (
	Key = terminalconfig.Key + ".modal"
	// Base image or Modal im- image ID for sandboxes.
	Image = Key + ".image"
	// Modal token ID (uses ~/.modal.toml if empty).
	TokenID     = Key + ".token_id"
	TokenSecret = Key + ".token_secret"
)
