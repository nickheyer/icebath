package server

import (
	"github.com/lotekrelay/icebath/v2/internal/config"
	generationconfig "github.com/lotekrelay/icebath/v2/internal/generation/config"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/generate/v1/generatev1connect"
)

// Manages names this service as the one that chooses the image and video services.
func (s *service) Manages() map[string]*config.Domain {
	images := &config.Domain{Domain: "generate.images", Service: generatev1connect.GenerateServiceName, RPCs: []string{"List", "Choose"},
		Label: "Images"}
	videos := &config.Domain{Domain: "generate.videos", Service: generatev1connect.GenerateServiceName, RPCs: []string{"List", "Choose"},
		Label: "Videos"}
	switched := videos.Clone()
	switched.RPCs = []string{"List", "Videos"}
	return map[string]*config.Domain{
		generationconfig.ImageProvider: images,
		generationconfig.VideoProvider: videos,
		generationconfig.VideoEnabled:  switched,
	}
}
