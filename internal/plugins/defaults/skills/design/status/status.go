package status

import (
	"context"

	designconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/design/payload"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type report struct {
	packs *packs.Packs
}

func Register(registry *status.Registry, p *packs.Packs) {
	registry.Register(report{packs: p})
}

// Sections reports design pack status, Impeccable engine/checks, Hallmark lint, and check tallies.
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	var on []string
	// Manifests are read only when a pack is on, so a profile with every pack off reads nothing.
	var manifests map[string]payload.Manifest
	for _, pack := range packs.List() {
		if cfg.GetBool(pack.Key) {
			if manifests == nil {
				manifests = r.packs.Manifests(cfg)
			}
			on = append(on, pack.Title+" "+manifests[pack.Name].Version)
		}
	}
	row := status.Row{Label: "Design skills", Value: strs.And(on), Mark: status.Good}
	if len(on) == 0 {
		row.Value, row.Mark = "Off", status.Off
	}
	if over := packs.Overrides(cfg); len(over) > 0 {
		row.Notes = append(row.Notes, over...)
	}
	if ask.Depth != status.Brief && len(on) > 0 {
		if packs.On(cfg, packs.Impeccable) {
			engine := status.Row{Label: "Impeccable engine", Mark: status.Good}
			resolver, found, _, err := r.packs.Engine(ctx, cfg, false)
			switch {
			case resolver == nil:
				engine.Value, engine.Mark = "Resolution failed", status.Bad
				engine.Notes = []string{strs.Full(err.Error())}
			case err != nil:
				engine.Value, engine.Mark = "Engine "+resolver.Pinned()+" not installed", status.Warn
				engine.Notes = []string{"Edit checks are skipped until installed. Run /design engine install to download it."}
			default:
				engine.Value = found.Program
			}
			if packs.HooksOff(cfg) {
				engine.Rows = append(engine.Rows, status.Row{Label: "Checks", Value: "Off", Mark: status.Off})
			}
			row.Rows = append(row.Rows, engine)
		}
		if packs.On(cfg, packs.Hallmark) {
			lint := status.Row{Label: "Hallmark lint", Value: "Disabled", Mark: status.Off}
			projects := cfg.GetStringSlice(designconfig.HallmarkLintProjects)
			switch {
			case cfg.GetBool(designconfig.HallmarkLint):
				lint.Value, lint.Mark = "All projects", status.Good
			case len(projects) > 0:
				lint.Value, lint.Mark = strs.And(projects), status.Good
			}
			if _, ok := r.packs.Node(); !ok && lint.Mark == status.Good {
				lint.Mark = status.Warn
				lint.Notes = []string{"Node is not installed; /hallmark-install-hook installs it."}
			}
			row.Rows = append(row.Rows, lint)
		}
		said, titles := r.packs.Said(), packs.CheckTitles()
		for _, check := range []string{packs.ImpeccableEdit, packs.ImpeccableStop, packs.HallmarkLint} {
			if value := said[titles[check]]; value != "" {
				row.Rows = append(row.Rows, status.Row{Label: titles[check], Value: value})
			}
		}
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}
