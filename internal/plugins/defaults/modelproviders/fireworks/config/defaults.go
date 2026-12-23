package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares what Fireworks AI keys look like, so one is masked wherever it shows up.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `fw-[A-Za-z0-9]{30,}`}, {Pattern: `fw_[A-Za-z0-9]{30,}`}, {Pattern: `fpk_[A-Za-z0-9]{30,}`},
	}})
}
