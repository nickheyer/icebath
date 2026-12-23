package security

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/vault"
)

type checks struct {
	vault *vault.Vault
}

// Register adds vault key permission and storage security checks.
func Register(host *security.Security, store *vault.Vault) {
	host.Register(checks{vault: store})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "vault.key", Title: "Vault key", Run: c.key}}
}

func (c checks) key(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	where, err := c.vault.Key(cfg)
	if err != nil {
		return nil, err
	}
	if where.Storage != "file" || where.Path == "" {
		return nil, nil
	}
	var out []security.Finding
	reach, err := security.Others(where.Path)
	if err != nil {
		return nil, err
	}
	if reach.Open() {
		path := where.Path
		out = append(out, security.Finding{Key: "open", Severity: security.High, Title: "Others can read the vault key",
			About:   reach.Subject() + " can " + reach.Said() + " " + path + " and decrypt all stored vault items.",
			Fix:     "Restrict " + path + " permissions to your user, or move the key to the keychain with /vault key move keychain.",
			Repairs: "Restricts " + path + " access to your user only.",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "Restricted the vault key to your user only.", nil
			}})
	}
	out = append(out, security.Finding{Key: "beside", Severity: security.Low, Title: "The vault key is stored next to the vault",
		About:   "The vault key is stored as a file alongside the encrypted vault, so copies or backups of the profile folder include both.",
		Fix:     "Move the key to the system keychain with /vault key move keychain.",
		Repairs: "Moves the vault key to " + where.Keychain + ".",
		Repair: func(context.Context) (string, error) {
			moved, err := c.vault.MoveKey(cfg, "keychain")
			if err != nil {
				return "", err
			}
			return "The vault key is now in " + moved.Keychain + ".", nil
		}})
	return out, nil
}
