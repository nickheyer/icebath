package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "op_cache.json"}}})
	cfg.Register(config.Sections{
		{
			Key:    Key,
			Parent: secretsconfig.Key,
			Title:  "1Password",
			About:  "Load API keys from 1Password",
			Order:  10,
			Settings: []config.Setting{
				{Key: Enabled, Title: "Enabled", About: "Load API keys and other variables from 1Password.", Default: false, Custom: true},
				{Key: References, Title: "Variables", About: "Map environment variables to 1Password secret references.",
					Default: map[string]any{}, Custom: true, Entry: &config.Entry{Noun: "variable", Name: "Variable", Fields: []config.Setting{
						{Title: "Reference", About: "1Password reference for this value.", Default: "",
							Starts: []string{"op://"}},
					}}},
				{Key: Account, Title: "Account", About: "1Password account to use.", Default: "",
					Empty: true, Picks: Accounts, Custom: true},
				{Key: Override, Title: "Override existing", About: "Override values from your shell or keys file.", Default: true},
				{Key: TokenEnv, Title: "Token variable", About: "Environment variable containing a service account token.",
					Help: "Without a token, uses the account signed in through the op CLI.", Default: DefaultTokenEnv, Advanced: true},
				{Key: Binary, Title: "Program", About: "Path to the op executable.", Default: "", Empty: true, Advanced: true,
					Path: &config.Path{Kind: config.PathProgram, Exists: true}},
				{Key: CacheTTL, Title: "Cache duration", About: "How long to cache 1Password secrets.", Default: 5 * time.Minute,
					Min: config.Bound(0), Advanced: true},
				{Key: Timeout, Title: "Timeout", About: "Maximum time to load secrets before continuing without them.", Default: 2 * time.Minute,
					Min: config.Bound(time.Second), DefaultBelow: true, Advanced: true},
			},
		},
		{
			Key:    VaultKey,
			Parent: vaultconfig.Key,
			Title:  "1Password",
			About:  "Website accounts from your 1Password vault",
			Order:  10,
			Settings: []config.Setting{
				{Key: VaultEnabled, Title: "Accounts", About: "Use 1Password accounts for autofill. Requires the op CLI.",
					Default: true, Custom: true},
				{Key: VaultAccount, Title: "Account", About: "1Password account for autofill.", Default: "",
					Empty: true, Picks: Accounts},
				{Key: VaultTokenEnv, Title: "Token variable", About: "Environment variable containing a service account token.",
					Help: "Allows account access without unlocking 1Password.", Default: DefaultTokenEnv, Advanced: true},
				{Key: VaultBinary, Title: "Program", About: "Path to the op executable.", Default: "", Empty: true, Advanced: true,
					Path: &config.Path{Kind: config.PathProgram, Exists: true}},
			},
		},
	})
}
