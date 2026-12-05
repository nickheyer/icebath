package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

const (
	Key = generationconfig.ImageKey + ".fal"
	// APIKey is the FAL key. KeyID and KeySecret are a key's ID and secret, used when APIKey is empty
	APIKey    = Key + ".api_key"
	KeyID     = Key + ".key_id"
	KeySecret = Key + ".key_secret"
	// Host of FAL's queue, fal.run when empty
	RunHost = Key + ".run_host"
	// Model is FAL's image model setting. An empty value selects the first text-to-image model in FAL's listing
	Model = Key + ".model"
	// UpscaleModel is the endpoint that upscales pictures. An empty value selects the first fitting upscaler in FAL's listing.
	UpscaleModel = Key + ".upscale_model"

	VideoKey   = generationconfig.VideoKey + ".fal"
	VideoModel = VideoKey + ".model"
	// VideoUpscaleModel is the endpoint that upscales videos. An empty value selects the first fitting video upscaler in FAL's listing.
	VideoUpscaleModel = VideoKey + ".upscale_model"
)

const (
	Name     = "fal"
	KeyLink  = "https://fal.ai/dashboard/keys"
	QueueRun = "fal.run"
	// Platform is FAL's Platform API, which lists the models, their prices and their request schemas.
	Platform = "https://api.fal.ai/v1"
	// Schemas is FAL's address for one endpoint's queue OpenAPI document, read when the Platform API does not return a document.
	Schemas = "https://fal.ai/api/openapi/queue/openapi.json"
)

// Upscalers returns FAL's listed upscalers for the kind, image or video, with their titles for the settings. The generate package sets
// it, because it reads the listing.
var Upscalers func(values *config.Config, kind string) []config.Option
