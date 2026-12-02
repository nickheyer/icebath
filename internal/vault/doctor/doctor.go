package doctor

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/vault"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct {
	vault *vault.Vault
}

// Registers the check of the autofill vault of the profile
func Register(host *doctor.Doctor, va *vault.Vault) {
	host.Register(checks{vault: va})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "vault.store", Title: "Autofill vault", Area: doctor.AreaSafety, Order: 20, Run: c.store}}
}

// Whether the vault of the profile opens with its key where the settings say it is, once it holds anything
func (c checks) store(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store := c.vault.Store(cfg)
	where, err := store.Location()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Where the key of the vault is can't be read", Detail: doctor.Said(err),
			Fix: "Open /vault to see the key, or move it again there.", Key: "location"}}, nil
	}
	if where.Storage == "none" {
		return nil, nil
	}
	items, err := store.Items()
	if err != nil {
		fix := "Put the key file back at " + where.Path + ", from a backup of the profile."
		if where.Storage == "keychain" {
			fix = "Unlock the keychain of this computer, or put the key back in it under " + where.Service + "."
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: "The autofill vault does not open with its key", Detail: doctor.Said(err), Fix: fix,
			Key: "locked"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "The autofill vault opens", Detail: strs.Count(len(items), "item")}}, nil
}
