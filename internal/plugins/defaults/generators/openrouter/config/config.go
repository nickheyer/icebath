package config

import generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"

const (
	Key         = generationconfig.ImageKey + ".openrouter"
	Model       = Key + ".model"
	AspectRatio = Key + ".aspect_ratio"
	// Surface selects the API endpoint ("images" or "chat"); empty picks automatically per model.
	Surface           = Key + ".surface"
	Timeout           = Key + ".timeout"
	Resolution        = Key + ".resolution"
	Quality           = Key + ".quality"
	Background        = Key + ".background"
	OutputFormat      = Key + ".output_format"
	OutputCompression = Key + ".output_compression"
	Seed              = Key + ".seed"
	Count             = Key + ".count"

	VideoKey   = generationconfig.VideoKey + ".openrouter"
	VideoModel = VideoKey + ".model"
)

const Name = "openrouter"
