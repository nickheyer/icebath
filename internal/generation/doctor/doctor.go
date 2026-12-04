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

// Registers the check of the services that draw pictures and make videos
func Register(host *doctor.Doctor, gn *generation.Generation) {
	host.Register(checks{generation: gn})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "generation.services", Title: "Images and videos", Area: doctor.AreaTools, Order: 60, Run: c.services}}
}

// Whether the service of each kind the agent makes is one icebath has and is set up: a chosen one no plugin brings is let go on repair,
// so the first one set up draws
func (c checks) services(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	var out []doctor.Finding
	for _, kind := range []struct {
		kind    generation.Kind
		what    string
		setting string
		page    string
	}{{generation.Image, "Pictures", generationconfig.ImageProvider, "/images"}, {generation.Video, "Videos", generationconfig.VideoProvider, "/videos"}} {
		if !generation.On(cfg, kind.kind) {
			continue
		}
		service, err := c.generation.Active(cfg, kind.kind)
		var unregistered *generation.Unregistered
		switch {
		case errors.As(err, &unregistered):
			setting := kind.setting
			out = append(out, doctor.Finding{Status: doctor.Fail, Text: kind.what + " use the service " + unregistered.Name + ", which no plugin provides",
				Key: "unknown:" + string(kind.kind), Fix: "Pick a service in " + kind.page + ".",
				Repair: func(context.Context) (string, error) {
					return kind.what + " go to the first service set up", cfg.Set(setting, generationconfig.Auto)
				}})
		case err != nil:
			out = append(out, doctor.Finding{Status: doctor.Note, Text: kind.what + " have no service set up", Key: "none:" + string(kind.kind),
				Fix: "Set one up in " + kind.page + "."})
		case !service.Set(cfg):
			out = append(out, doctor.Finding{Status: doctor.Warn, Text: kind.what + " go to " + service.Title + ", which is not set up",
				Key: "unset:" + string(kind.kind), Fix: "Give " + service.Title + " its key in " + kind.page + ", or pick another service there."})
		default:
			out = append(out, doctor.Finding{Status: doctor.Good, Text: kind.what + " go to " + service.Title, Key: "ok:" + string(kind.kind)})
		}
	}
	return out, nil
}
