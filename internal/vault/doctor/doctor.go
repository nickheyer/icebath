package doctor

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/vault"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct {
	vault *vault.Vault
}

// Register adds the autofill vault health check.
func Register(host *doctor.Doctor, va *vault.Vault) {
	host.Register(checks{vault: va})
}

func (c checks) Checks(*config.Config) []doctor.Check {
	return []doctor.Check{{Name: "vault.store", Title: "Autofill vault", Area: doctor.AreaSafety, Order: 20, Run: c.store}}
}

// store verifies that a populated vault can be decrypted with its configured key.
func (c checks) store(_ context.Context, cfg *config.Config) ([]doctor.Finding, error) {
	store := c.vault.Store(cfg)
	where, err := store.Location()
	if err != nil {
		return []doctor.Finding{{Status: doctor.Fail, Text: "Vault key location is unreadable", Detail: doctor.Said(err),
			Fix: "See where the key is expected with /vault key, and move it with /vault key move keychain or /vault key move file.",
			Key: "location"}}, nil
	}
	if where.Storage == "none" {
		return nil, nil
	}
	items, err := store.Items()
	if err != nil {
		fix := "Restore the key file at " + where.Path + " from a profile backup."
		if where.Storage == "keychain" {
			fix = "Unlock the system keychain, or restore the key under " + where.Service + "."
		}
		return []doctor.Finding{{Status: doctor.Fail, Text: "Cannot decrypt the autofill vault with its key", Detail: doctor.Said(err), Fix: fix,
			Key: "locked"}}, nil
	}
	return []doctor.Finding{{Status: doctor.Good, Text: "Autofill vault decrypts normally", Detail: strs.Count(len(items), "item")}}, nil
}
