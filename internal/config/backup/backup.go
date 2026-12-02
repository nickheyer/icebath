package backup

import (
	"github.com/nickheyer/icebath/v2/internal/backup"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
)

type kept struct{}

func Register(host *backup.Backup) {
	host.Register(kept{})
}

// The settings of the profile and those every profile shares, each holding the keys a setting keeps among the rest, the variables of
// the profile, and the record of the defaults of the container image that went in, so a restore never brings back one a person removed
func (kept) Keeps(*config.Config) []backup.Kept {
	return []backup.Kept{
		{Path: "config.yaml", Kind: backup.State, Title: "Settings", Mixed: true},
		{Path: ".env", Kind: backup.Secret, Title: "Keys"},
		{Path: "config.yaml", Shared: true, Kind: backup.State, Title: "Shared settings", Mixed: true},
		{Path: config.SeedRecord, Shared: true, Kind: backup.State},
	}
}

// A config.yaml without the keys and passwords its settings keep, as an export of a profile writes it
func (kept) Scrub(cfg *config.Config, at backup.Kept, data []byte) []byte {
	if at.Path != "config.yaml" {
		return data
	}
	return profile.Unkeyed(cfg, data)
}

// A config.yaml of an archive without keys, with those of the settings in use put back, so a restore keeps the keys this computer has
func (kept) Rekey(cfg *config.Config, at backup.Kept, data, live []byte) []byte {
	if at.Path != "config.yaml" {
		return data
	}
	return profile.Rekeyed(cfg, data, live)
}
