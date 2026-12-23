package config

import (
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

const (
	Key = generationconfig.ImageKey + ".fal"
	// APIKey is the FAL key. KeyID and KeySecret provide separate credentials when APIKey is empty.
	APIKey    = Key + ".api_key"
	KeyID     = Key + ".key_id"
	KeySecret = Key + ".key_secret"
	// RunHost is the base host for FAL queue requests, defaulting to fal.run when empty; a full URL is the queue origin as written.
	RunHost = Key + ".run_host"
	// Model is FAL's image model setting. When unset, it uses the first text-to-image model in FAL's listing.
	Model = Key + ".model"
	// UpscaleModel is the image upscaling model. When unset, it uses the first matching upscaler in FAL's listing.
	UpscaleModel = Key + ".upscale_model"

	VideoKey   = generationconfig.VideoKey + ".fal"
	VideoModel = VideoKey + ".model"
	// VideoUpscaleModel is the video upscaling model. When unset, it uses the first matching video upscaler in FAL's listing.
	VideoUpscaleModel = VideoKey + ".upscale_model"
)

const (
	Name     = "fal"
	KeyLink  = "https://fal.ai/dashboard/keys"
	QueueRun = "fal.run"
	// Platform is FAL's Platform API base URL for models, pricing, and schemas.
	Platform = "https://api.fal.ai/v1"
	// Schemas is FAL's fallback OpenAPI endpoint used when the Platform API does not return a schema.
	Schemas = "https://fal.ai/api/openapi/queue/openapi.json"
)
