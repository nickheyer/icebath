package doctor

import (
	"context"
	"errors"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/generation"
	generationconfig "github.com/nickheyer/icebath/v2/internal/generation/config"
)

type checks struct {
	generation *generation.Generation
}

// Register adds the media generation health check.
func Register(host *doctor.Doctor, gn *generation.Generation) {
	host.Register(checks{generation: gn})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "generation.services", Title: "Images and videos", Area: doctor.AreaTools, Order: 60, Run: c.services}}
}

// services checks whether enabled image and video generation providers are registered and configured.
func (c checks) services(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, kind := range []struct {
		kind    generation.Kind
		what    string
		setting string
		page    string
	}{{generation.Image, "Images", generationconfig.ImageProvider, "/images"}, {generation.Video, "Videos", generationconfig.VideoProvider, "/videos"}} {
		if !generation.On(cfg, kind.kind) {
			continue
		}
		service, err := c.generation.Active(cfg, kind.kind)
		var unregistered *generation.Unregistered
		var unconfigured *generation.Unconfigured
		switch {
		case errors.As(err, &unregistered):
			setting := kind.setting
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: kind.what + " use unknown service " + unregistered.Name,
				Key: "unknown:" + string(kind.kind), Fix: "Pick a service in " + kind.page + ".",
				Repair: func(context.Context) (string, error) {
					return kind.what + " reset to Automatic", cfg.Set(setting, generationconfig.Auto)
				}})
		case errors.As(err, &unconfigured):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: kind.what + " use " + unconfigured.Service.Title + ", which is not configured",
				Key: "unset:" + string(kind.kind), Fix: "Configure " + unconfigured.Service.Title + " in " + kind.page + ", or pick another service there."})
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: kind.what + " have no service configured", Key: "none:" + string(kind.kind),
				Fix: "Configure a service in " + kind.page + "."})
		case !service.Set(cfg):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: kind.what + " use " + service.Title + ", which is not configured",
				Key: "unset:" + string(kind.kind), Fix: "Configure " + service.Title + " in " + kind.page + ", or pick another service there."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: kind.what + " use " + service.Title, Key: "ok:" + string(kind.kind)})
		}
	}
	return out, nil
}
