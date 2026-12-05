package config

import (
	"github.com/nickheyer/icebath/v2/internal/config"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

const (
	Key    = generationconfig.ImageKey + ".krea"
	APIKey = Key + ".api_key"
	// Model is Krea's image model setting. An empty value selects the first image model in Krea's API document.
	Model   = Key + ".model"
	Upscale = Key + ".upscale"
	// UpscaleModel is the endpoint that enhances pictures. An empty value selects the first fitting image enhancer in the API document.
	UpscaleModel = Key + ".upscale_model"

	VideoKey = generationconfig.VideoKey + ".krea"
	// VideoModel is Krea's video model setting. An empty value selects the first video model in Krea's API document.
	VideoModel = VideoKey + ".model"
	// VideoUpscaleModel is the endpoint that enhances videos. An empty value selects the first fitting video enhancer in the API document.
	VideoUpscaleModel = VideoKey + ".upscale_model"
)

const (
	Name    = "krea"
	KeyLink = "https://www.krea.ai/settings/api-tokens"
	BaseURL = "https://api.krea.ai"
	// Document is the path to Krea's OpenAPI document. The document lists every endpoint with its request schema and price.
	Document = "/openapi.json"
)

// Enhancers returns the enhancers in Krea's API document for the kind, image or video, with their titles for the settings. The generate
// package sets it, because it reads the document.
var Enhancers func(values *config.Config, kind string) []config.Option
