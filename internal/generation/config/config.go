package config

const (
	ImageKey = "image_gen"
	// ImageProvider selects the image generation service (defaults to Auto).
	ImageProvider = ImageKey + ".provider"
	// ImageParallel caps concurrent image generation requests per reply.
	ImageParallel = ImageKey + ".max_parallel_requests"
	ImageDebug    = ImageKey + ".debug"

	VideoKey = "video_gen"
	// VideoEnabled controls whether video generation and video_generate are enabled.
	VideoEnabled = VideoKey + ".enabled"
	// VideoProvider selects the video generation service (defaults to Auto).
	VideoProvider = VideoKey + ".provider"
	// Auto selects the first ready service.
	Auto = "auto"
)

// Model picker setting key prefixes for Images and Videos settings pages (e.g., "image-model:fal").
const (
	ImageModels = "image-model"
	VideoModels = "video-model"
)

// ImageModelOf returns the model picker setting key for service.
func ImageModelOf(service string) string {
	return ImageModels + ":" + service
}

// VideoModelOf returns the model picker setting key for service.
func VideoModelOf(service string) string {
	return VideoModels + ":" + service
}

// Bounds for image_gen.max_parallel_requests.
const (
	MinParallel = 1
	MaxParallel = 8
)
