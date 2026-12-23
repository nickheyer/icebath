package pet

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	petconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/companions/pet/store"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/pet"
)

type checks struct{}

func registerSecurity(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "pet.index", Title: "Pet download source", Run: index}}
}

// index flags a pet catalog URL using plain HTTP, which allows network tampering with downloaded pets.
func index(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	address := store.IndexOf(cfg)
	if !security.Cleartext(address) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.Low, Title: "Pet index uses plain HTTP",
		About: "An attacker on the network between this computer and " + security.Shown(address) + " could modify the catalog and serve " +
			"untrusted pets.",
		Fix:     "Set Index to an https:// URL in /settings under Pet.",
		Repairs: "Resets Index to " + pet.Index + ".",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Change(petconfig.Index, nil); err != nil {
				return "", err
			}
			return "Reset Index to " + pet.Index + ".", nil
		}}}, nil
}
