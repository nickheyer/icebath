package doctor

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/languages"
	languagesconfig "github.com/nickheyer/icebath/v2/internal/languages/config"
	"github.com/nickheyer/icebath/v2/pkg/lang"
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

// Whether the language the settings name is one the profile has
func (c checks) use(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	said := lang.Of(ctx)
	written := strings.TrimSpace(cfg.GetString(languagesconfig.Use))
	if written != "" && c.languages.Chosen(cfg) == "" {
		return []doctor.Finding{{Status: doctor.Warn, Text: said.T("The language the settings name is not one icebath has"),
			Detail: written, Fix: said.T("Pick a language in /language, or set Language back to Automatic."), Key: "unknown"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: said.T("icebath speaks %s to the people of this profile",
		c.languages.For(cfg).Endonym()), Key: "spoken"}}, nil
}

// Whether the profile's own catalogs, the catalog folder and the packs of its extensions read, keep the placeholders of their English
// and name only what icebath says
func (c checks) catalogs(ctx context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	said := lang.Of(ctx)
	var findings []doctor.Finding
	for _, problem := range c.languages.Problems(cfg) {
		findings = append(findings, doctor.Finding{Status: doctor.Warn, Text: said.Say(problem.Text), Detail: said.Say(problem.Where),
			Fix: said.T("Correct the catalog, or remove what it says wrongly: icebath says the English of those texts meanwhile."),
			Key: problem.Language + ":" + problem.Where.String() + ":" + problem.Text.String()})
	}
	if len(findings) == 0 {
		return []doctor.Finding{{Status: doctor.Good, Text: said.T("Every catalog of the profile reads and keeps the placeholders of its English"),
			Key: "whole"}}, nil
	}
	return findings, nil
}
