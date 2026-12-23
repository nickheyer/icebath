package doctor

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	languagesconfig "github.com/lotekrelay/icebath/v2/internal/languages/config"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type checks struct {
	languages *languages.Languages
}

func Register(host *doctor.Doctor, l *languages.Languages) {
	host.Register(checks{languages: l})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{
		{Name: "language.use", Title: "Language", Area: doctor.AreaSettings, Order: 60, Run: c.use},
		{Name: "language.catalogs", Title: "Language catalogs", Area: doctor.AreaSettings, Order: 61, Run: c.catalogs},
	}
}

// use checks whether the configured language is available for the profile.
func (c checks) use(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	said := lang.Of(ctx)
	written := strings.TrimSpace(cfg.GetString(languagesconfig.Use))
	if written != "" && c.languages.Chosen(cfg) == "" {
		return []doctor.Finding{{Status: doctor.Warn, Text: said.T("The configured language is not available"),
			Detail: written, Fix: said.T("Pick a language in /language, or reset Language."), Key: "unknown"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: said.T("icebath uses %s for this profile",
		c.languages.For(cfg).Endonym()), Key: "spoken"}}, nil
}

// catalogs validates the profile's custom catalogs, the override folder, the catalogs a program that embeds the server carries, and
// extension packs, judging unknown texts against icebath's own and those of the clients that carry catalogs now.
func (c checks) catalogs(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	said := lang.Of(ctx)
	var findings []doctor.Finding
	for _, problem := range c.languages.Problems(cfg) {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: said.Say(problem.Text), Detail: said.Say(problem.Where),
			Fix: said.T("Fix the catalog or remove the invalid entries. icebath falls back to English for those strings."),
			Key: problem.Language + ":" + problem.Where.String() + ":" + problem.Text.String()})
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: said.T("All profile catalogs are readable with valid placeholders"),
			Key: "whole"}}, nil
	}
	return findings, nil
}
