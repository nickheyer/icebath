package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

type checks struct {
	languages *languages.Languages
}

func Register(host *security.Security, l *languages.Languages) {
	host.Register(checks{languages: l})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "language.overlay", Title: "Catalog folder permissions", Run: c.overlay}}
}

// overlay checks whether catalog directories are writable by other users, who could change icebath's messages and approval prompts.
func (c checks) overlay(ctx context.Context, cfg *config.Config) ([]security.Finding, error) {
	said := lang.Of(ctx)
	var found []security.Finding
	for _, dir := range c.languages.Folders(cfg) {
		reach, err := security.Others(dir)
		if err != nil {
			return nil, err
		}
		if !reach.Write {
			continue
		}
		found = append(found, security.Finding{Key: dir, Severity: security.High,
			Title: said.T("Catalog folder %s is writable by others", dir),
			About: said.T("%s can modify catalogs there, changing icebath's messages and approval prompts (for example, swapping Allow and Deny).",
				reach.Subject()),
			Fix:     said.T("Restrict folder permissions to your user account, or let icebath repair it."),
			Repairs: said.T("Makes the folder readable and writable only by you."),
			Repair: func(context.Context) (string, error) {
				if err := security.Private(dir); err != nil {
					return "", err
				}
				return said.T("Restricted %s permissions to your account.", dir), nil
			}})
	}
	return found, nil
}
