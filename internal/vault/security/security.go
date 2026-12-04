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

// Whether the key that encrypts the vault of a profile opens it for more than the user: a key others read, or one kept beside the vault
// where every copy of the profile's folder carries both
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
			About:   reach.Subject() + " may " + reach.Said() + " " + path + ", and with it open every account the vault keeps.",
			Fix:     "Let only you read " + path + ", or move the key to the keychain in /vault.",
			Repairs: "Lets only you read and change " + path + ".",
			Repair: func(context.Context) (string, error) {
				if err := security.Private(path); err != nil {
					return "", err
				}
				return "The vault key is now readable only by you.", nil
			}})
	}
	out = append(out, security.Finding{Key: "beside", Severity: security.Low, Title: "The vault key is stored next to the vault",
		About: "The key is a file in the profile folder next to the accounts it encrypts, so anyone with a backup or a copy of that folder can open " +
			"them.",
		Fix:     "Move the key to this computer's keychain in /vault.",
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
