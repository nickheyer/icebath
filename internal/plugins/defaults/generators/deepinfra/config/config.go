package config

import generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"

const (
	Key     = generationconfig.ImageKey + ".deepinfra"
	Model   = Key + ".model"
	BaseURL = Key + ".base_url"

	VideoKey   = generationconfig.VideoKey + ".deepinfra"
	VideoModel = VideoKey + ".model"
)

const Name = "deepinfra"
