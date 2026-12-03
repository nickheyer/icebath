package config

import generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"

const (
	Key         = generationconfig.ImageKey + ".openrouter"
	Model       = Key + ".model"
	AspectRatio = Key + ".aspect_ratio"
	// Endpoint image requests go to: images, chat, or picked per model when empty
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

// Default models of images and of videos.
const (
	DefaultImageModel = "openai/gpt-5.4-image-2"
	DefaultVideoModel = "minimax/hailuo-3-max"
)
