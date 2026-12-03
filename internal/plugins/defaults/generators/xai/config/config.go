package config

import generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"

const (
	ImageKey   = generationconfig.ImageKey + ".xai"
	ImageModel = ImageKey + ".model"
	Resolution = ImageKey + ".resolution"

	VideoKey   = generationconfig.VideoKey + ".xai"
	VideoModel = VideoKey + ".model"
)

// Settings of xAI's storage of what it makes, below the image or video key
const (
	StorageEnabled = ".storage.enabled"
	StoragePublic  = ".storage.public_url"
	StorageExpires = ".storage.expires_after"
)

const Name = "xai"

// Default models of images and of videos made from text.
const (
	DefaultImageModel = "grok-imagine-image"
	DefaultVideoModel = "grok-imagine-video"
)
