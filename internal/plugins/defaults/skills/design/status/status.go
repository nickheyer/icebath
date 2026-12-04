package status

import (
	"context"

	designconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/packs"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type report struct {
	packs *packs.Packs
}

func Register(registry *status.Registry, p *packs.Packs) {
	registry.Register(report{packs: p})
}

// The design packs among the extensions: which are on. Impeccable's engine and checks, Hallmark's lint and the runs of the checks since
// icebath started in the full report
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	cfg := ask.Config
	var on []string
	for _, pack := range packs.List() {
		if cfg.GetBool(pack.Key) {
			on = append(on, pack.Title+" "+pack.Manifest.Version)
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
				engine.Value, engine.Mark = "Can't be looked for", status.Bad
				engine.Notes = []string{strs.Full(err.Error())}
			case err != nil:
				engine.Value, engine.Mark = "Engine "+resolver.Pinned()+" not on this computer", status.Warn
				engine.Notes = []string{"Its checks of what the agent writes wait for it. /design engine install downloads it."}
			default:
				engine.Value = found.Program
			}
			if packs.HooksOff(cfg) {
				engine.Rows = append(engine.Rows, status.Row{Label: "Checks", Value: "Off", Mark: status.Off})
			}
			row.Rows = append(row.Rows, engine)
		}
		if packs.On(cfg, packs.Hallmark) {
			lint := status.Row{Label: "Hallmark lint", Value: "Nowhere", Mark: status.Off}
			projects := cfg.GetStringSlice(designconfig.HallmarkLintProjects)
			switch {
			case cfg.GetBool(designconfig.HallmarkLint):
				lint.Value, lint.Mark = "Every project", status.Good
			case len(projects) > 0:
				lint.Value, lint.Mark = strs.And(projects), status.Good
			}
			if _, ok := r.packs.Node(); !ok && lint.Mark == status.Good {
				lint.Mark = status.Warn
				lint.Notes = []string{"Node, which the lint runs on, is not installed. /hallmark-install-hook installs it."}
			}
			row.Rows = append(row.Rows, lint)
		}
		said := r.packs.Said()
		for _, check := range []string{packs.ImpeccableEdit, packs.ImpeccableStop, packs.HallmarkLint} {
			if value := said[packs.CheckTitles[check]]; value != "" {
				row.Rows = append(row.Rows, status.Row{Label: packs.CheckTitles[check], Value: value})
			}
		}
	}
	return []status.Section{{Name: status.Extensions, Rows: []status.Row{row}}}
}
