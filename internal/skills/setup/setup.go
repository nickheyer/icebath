package setup

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

type blank struct {
	skills *skills.Registry
}

// Register registers the blank-slate opt-out from bundled skills.
func Register(host *setup.Setup, registry *skills.Registry) {
	host.Register(blank{skills: registry})
}

func (blank) Steps(*config.Config) []setup.Step { return nil }

// Blank opts the profile out of bundled skills so later syncs do not add them back, then syncs once so the essential skills, which
// are always seeded, are in place.
func (b blank) Blank(*config.Config) []setup.Blank {
	return []setup.Blank{{
		ID:    "skills.bundled",
		Title: "Bundled skills",
		Said:  "off except essential skills",
		Apply: func(ctx context.Context, cfg *config.Config) error {
			scope := b.skills.Scope(cfg, "")
			if _, _, err := scope.OptOut(true); err != nil {
				return err
			}
			_, err := scope.Sync(ctx)
			return err
		},
		Holds: func(cfg *config.Config) bool { return fsx.Exists(b.skills.Scope(cfg, "").OptOutMarker()) },
	}}
}
