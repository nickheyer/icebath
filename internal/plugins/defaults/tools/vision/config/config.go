package config

import (
	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

const (
	Key              = toolsconfig.Key + ".vision"
	EmbedTargetBytes = Key + ".embed_target_bytes"
	MaxCallsPerImage = Key + ".max_calls_per_image"
	SubagentLooks    = Key + ".subagent_calls_per_image"
	Video            = Key + ".video"
	Debug            = Key + ".debug"
)

// Auxiliary task names used by vision tools.
const (
	Task      = auxiliaryconfig.Vision
	VideoTask = "video"
)

// Setting keys nested under the vision auxiliary task.
const (
	DownloadTimeout = "download_timeout"
	Temperature     = auxiliaryconfig.Temperature
	MaxConcurrency  = "max_concurrency"
)
