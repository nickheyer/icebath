package backup

import (
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// Keeps returns the profile and shared files included in backups.
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "config.yaml", Kind: backup.State, Title: "Settings", Mixed: true},
		{Path: ".env", Kind: backup.Secret, Title: "Keys"},
		{Path: "config.yaml", Shared: true, Kind: backup.State, Title: "Shared settings", Mixed: true},
		{Path: config.SeedRecord, Shared: true, Kind: backup.State},
	}
}

// Scrub strips credentials from config.yaml for secret-free backups. Unparseable YAML is rejected
// because credentials cannot be reliably separated from other settings.
func (kept) Scrub(cfg *config.Config, at backup.Kept, data []byte) ([]byte, error) {
	if at.Path != "config.yaml" {
		return data, nil
	}
	stripped, err := profile.Unkeyed(cfg, data)
	if unparsed, ok := errors.AsType[*config.UnparsedError](err); ok {
		file := "config.yaml in profile " + cfg.Profile()
		if at.Shared {
			file = "The shared config.yaml"
		}
		return nil, errors.New(unparsed.Refusal(file, "it cannot be backed up without its keys", "back up again"))
	}
	return stripped, err
}

// Rekey restores active machine credentials into an imported config.yaml.
func (kept) Rekey(cfg *config.Config, at backup.Kept, data, live []byte) []byte {
	if at.Path != "config.yaml" {
		return data
	}
	return profile.Rekeyed(cfg, data, live)
}
