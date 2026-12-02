package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	petconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/pet"
)

type checks struct{}

func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "pet.index", Title: "Where pets are downloaded from", Run: index}}
}

// Whether the index of pets is read over plain HTTP, so someone on the network could hand over pets of their own making
func index(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := store.IndexOf(cfg)
	if !security.Cleartext(address) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "The index of pets is read over plain HTTP",
		About: "Someone on the network between this computer and " + security.Shown(address) + " could change the list and the pets it " +
			"names, and have icebath download and draw pictures of their choosing.",
		Fix:     "Set Index to an https address in /settings, under Pet.",
		Repairs: "Sets Index back to " + pet.Index + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(petconfig.Index, nil); err != nil {
				return "", err
			}
			return "Set Index back to " + pet.Index + ".", nil
		}}}, nil
}
