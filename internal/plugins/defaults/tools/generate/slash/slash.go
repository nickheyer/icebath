package slash

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/generation"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/slash/views"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type commands struct {
	services *generation.Generation
}

// Register adds /images and /videos to registry. services lists the generation services of each kind and how each stands.
func Register(registry *slash.Registry, services *generation.Generation) {
	c := commands{services: services}
	images := views.Of("images", "[@profile] [service or words to search]", "Choose the image generation service", c.kind(generation.Image, "image"))
	images.Aliases = []string{"imagegen"}
	videos := views.Of("videos", "[@profile] [service or words to search]", "Choose the video generation service", c.kind(generation.Video, "video"))
	videos.Aliases = []string{"videogen"}
	registry.Register(slash.Commands{images, videos})
}

// kind returns what a kind's command answers with: whether generation of the kind is on, which service serves it, and how every
// service of the kind stands.
func (c commands) kind(kind generation.Kind, noun string) views.Said {
	return func(_ context.Context, cfg *config.Config, _ *slash.Call, _ string) (string, error) {
		standing := c.services.Standing(cfg, kind)
		var lines []string
		switch serving := standing.Serving(); {
		case !generation.On(cfg, kind):
			lines = append(lines, strs.Capital(noun)+" generation is off.")
		case serving == "":
			lines = append(lines, "No "+noun+" generation service is ready.")
		default:
			lines = append(lines, strs.Capital(noun)+" generation uses "+serving+".")
		}
		for i, service := range standing.Services {
			lines = append(lines, "- "+strs.Filled(service.Title, service.Name)+" ("+service.Name+"): "+standing.State(i).String())
		}
		return strings.Join(lines, "\n"), nil
	}
}
