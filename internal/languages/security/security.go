package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

type checks struct {
	languages *languages.Languages
}

func Register(host *security.Security, l *languages.Languages) {
	host.Register(checks{languages: l})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "language.overlay", Title: "Who can change the words icebath says", Run: c.overlay}}
}

// Whether people other than the owner may change the profile's own catalogs or the catalog folder, which would change what icebath says
// to the person, approval prompts among it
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
			Title: said.T("Others can change the words icebath says, in %s", dir),
			About: said.T("%s may change the catalogs there, and with them what icebath tells you, approval prompts among it: a prompt "+
				"could read Allow where it means Deny.", reach.Subject()),
			Fix:     said.T("Make the folder yours alone in your file manager, or let icebath repair it."),
			Repairs: said.T("Makes the folder readable and writable by you alone."),
			Repair: func(context.Context) (string, error) {
				if err := security.Private(dir); err != nil {
					return "", err
				}
				return said.T("The folder %s is yours alone now.", dir), nil
			}})
	}
	return found, nil
}
