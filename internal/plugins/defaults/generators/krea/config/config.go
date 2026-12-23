package config

import (
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
)

const (
	Key    = generationconfig.ImageKey + ".krea"
	APIKey = Key + ".api_key"
	// Host is the address that receives generation, job and enhance requests: Krea's own API by default, or a Krea-compatible proxy.
	Host = Key + ".host"
	// Model is Krea's image model setting. When unset, it uses the first image model in Krea's API document.
	Model   = Key + ".model"
	Upscale = Key + ".upscale"
	// UpscaleModel is the model that enhances images. When unset, it uses the first matching image enhancer in the API document.
	UpscaleModel = Key + ".upscale_model"

	VideoKey = generationconfig.VideoKey + ".krea"
	// VideoModel is Krea's video model setting. When unset, it uses the first video model in Krea's API document.
	VideoModel = VideoKey + ".model"
	// VideoUpscaleModel is the model that enhances videos. When unset, it uses the first matching video enhancer in the API document.
	VideoUpscaleModel = VideoKey + ".upscale_model"
)

const (
	Name    = "krea"
	KeyLink = "https://www.krea.ai/settings/api-tokens"
	BaseURL = "https://api.krea.ai"
	// Document is the path to Krea's OpenAPI document containing endpoints, request schemas, and pricing.
	Document = "/openapi.json"
)
