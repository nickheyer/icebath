package security

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/vault"
)

type checks struct {
	vault *vault.Vault
}

// Whether the key that encrypts the vault of a profile opens it for more than the person: a key others read, or one kept beside the vault
// where every copy of the profile's folder carries both
func Register(host *security.Security, store *vault.Vault) {
	host.Register(checks{vault: store})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "vault.key", Title: "The key of the vault", Run: c.key}}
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
		out = append(out, security.Finding{Key: "open", Severity: security.High, Title: "Others can read the key of the vault",
			About:   reach.Subject() + " may " + reach.Said() + " " + path + ", and with it open every account the vault keeps.",
			Fix:     "Let only you read " + path + ", or move the key to the keychain in /vault.",
			Repairs: "Lets only you read and change " + path + ".",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "Only you may read the key of the vault now.", nil
			}})
	}
	out = append(out, security.Finding{Key: "beside", Severity: security.Low, Title: "The key of the vault is kept beside it",
		About: "The key is a file in the folder of the profile next to the accounts it encrypts, so a backup or a copy of the folder opens them " +
			"for whoever holds it.",
		Fix:     "Move the key to the keychain of this computer in /vault.",
		Repairs: "Moves the key of the vault to " + where.Keychain + ".",
		Repair: func(context.Context) (string, error) {
			moved, err := c.vault.MoveKey(cfg, "keychain")
			if err != nil {
				return "", err
			}
			return "The key of the vault is in " + moved.Keychain + " now.", nil
		}})
	return out, nil
}
