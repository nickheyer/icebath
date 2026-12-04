package status

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type report struct {
	languages *languages.Languages
}

func Register(host *status.Status, l *languages.Languages) {
	host.Register(report{languages: l})
}

// The language the profile speaks at every depth. How much of icebath it says and where its words come from in the full report
func (r report) Sections(ctx context.Context, ask status.Ask) []status.Section {
	said, cfg := lang.Of(ctx), ask.Config
	spoken := r.languages.For(cfg)
	row := status.Row{Label: said.T("Language"), Value: spoken.Endonym()}
	if r.languages.Chosen(cfg) == "" {
		row.Value = said.T("%s, from this computer's settings", spoken.Endonym())
	}
	if ask.Depth != status.Brief {
		reference := r.languages.Reference(cfg)
		row.Rows = append(row.Rows, status.Row{Label: said.T("Translated"),
			Value: said.T("%s of %s texts", said.Number(r.languages.Said(cfg, spoken.ID(), reference)), said.Number(len(reference)))})
		for _, source := range r.languages.Sources(cfg, spoken.ID()) {
			row.Rows = append(row.Rows, status.Row{Label: said.T("From"), Value: said.Say(source)})
		}
		if problems := len(r.languages.Problems(cfg)); problems > 0 {
			row.Mark = status.Warn
			row.Notes = append(row.Notes, said.N(problems, "One catalog has a problem, which /doctor language names.",
				"Catalogs have %d problems, which /doctor language names.", problems))
		}
	}
	return []status.Section{{Name: status.Profiles, Rows: []status.Row{row}}}
}
