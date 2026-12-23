package config

import generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"

const (
	ImageKey   = generationconfig.ImageKey + ".xai"
	ImageModel = ImageKey + ".model"
	Resolution = ImageKey + ".resolution"

	VideoKey   = generationconfig.VideoKey + ".xai"
	VideoModel = VideoKey + ".model"
)

// Storage setting suffixes appended to ImageKey or VideoKey.
const (
	StorageEnabled = ".storage.enabled"
	StoragePublic  = ".storage.public_url"
	StorageExpires = ".storage.expires_after"
)

const Name = "xai"
