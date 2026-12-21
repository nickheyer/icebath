package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{{
		Key:    Key,
		Parent: secretsconfig.Key,
		Title:  "Custom command",
		About:  "Load secrets from a custom command",
		Order:  30,
		Settings: []config.Setting{
			{Key: Enabled, Title: "Enabled", About: "Load API keys and other variables from your command.", Default: false, Custom: true,
				Domain: &config.Domain{
					Domain:   "secrets",
					Service:  secretsv1connect.SecretServiceName,
					RPCs:     []string{"Sources", "Switch", "Reload", "Preview"},
					Resource: Name,
					Label:    "Secrets",
				}},
			{Key: Command, Title: "Command", About: "Command to retrieve secrets, run through the system shell.",
				Help: "Must run without prompts and print only NAME=value lines. Error output is hidden.", Default: ""},
			{Key: Override, Title: "Override existing", About: "Override values from your shell or keys file.", Default: false},
			{Key: Helper, Title: "Command timeout", About: "Maximum time for one command invocation.", Default: 3 * time.Second,
				Min: config.Bound(100 * time.Millisecond), DefaultBelow: true, Advanced: true},
			{Key: Timeout, Title: "Load timeout", About: "Maximum total time to load secrets before continuing without them.", Default: 2 * time.Minute,
				Min: config.Bound(time.Second), DefaultBelow: true, Advanced: true},
		},
	}})
}
