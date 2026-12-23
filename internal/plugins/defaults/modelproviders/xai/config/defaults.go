package config

import "github.com/lotekrelay/icebath/v2/internal/config"

// Register declares what an xAI key looks like, so one is masked wherever it shows up.
func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Shapes: []config.CredentialShape{
		{Pattern: `xai-[A-Za-z0-9]{30,}`},
	}})
}
