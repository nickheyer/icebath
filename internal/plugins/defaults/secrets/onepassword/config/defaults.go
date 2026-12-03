package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Sections{
		{
			Key:    Key,
			Parent: secretsconfig.Key,
			Title:  "1Password",
			About:  "Load API keys from 1Password",
			Order:  10,
			Settings: []config.Setting{
				{Key: Enabled, Title: "Load", About: "Load API keys and other variables from 1Password.", Default: false, Custom: true},
				{Key: References, Title: "Variables", About: "The variables 1Password fills, each with the reference that holds its value.",
					Default: map[string]any{}, Custom: true, Entry: &config.Entry{Noun: "variable", Name: "Variable", Fields: []config.Setting{
						{Title: "Reference", About: "Where 1Password keeps the value.", Default: "",
							Starts: []string{"op://"}},
					}}},
				{Key: Account, Title: "Account", About: "The 1Password account that op signs in to.", Default: "",
					Empty: true, Picks: Accounts, Custom: true},
				{Key: Override, Title: "Replace", About: "Replace values that your shell or keys file already set.", Default: true},
				{Key: TokenEnv, Title: "Token", About: "The environment variable that holds a service account token.",
					Help: "With no token in it, icebath uses the account the op program is signed in to.", Default: DefaultTokenEnv, Advanced: true},
				{Key: Binary, Title: "Program", About: "The op program that icebath runs.", Default: "", Empty: true, Advanced: true,
					Path: &config.Path{Kind: config.PathProgram, Exists: true}},
				{Key: CacheTTL, Title: "Cache", About: "How long loaded values are reused before 1Password is asked again.", Default: 5 * time.Minute,
					Min: config.Bound(0), Advanced: true},
				{Key: Timeout, Title: "Timeout", About: "How long loading may take before icebath goes on without it.", Default: 2 * time.Minute,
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
				{Key: VaultEnabled, Title: "Accounts", About: "Offer website accounts from 1Password when its op program is installed.",
					Default: false, Custom: true},
				{Key: VaultAccount, Title: "Account", About: "The 1Password account the website accounts come from.", Default: "",
					Empty: true, Picks: Accounts},
				{Key: VaultTokenEnv, Title: "Token", About: "The environment variable that holds a service account token.",
					Help: "A token lets icebath read website accounts without unlocking 1Password.", Default: DefaultTokenEnv, Advanced: true},
				{Key: VaultBinary, Title: "Program", About: "The op program that icebath runs.", Default: "", Empty: true, Advanced: true,
					Path: &config.Path{Kind: config.PathProgram, Exists: true}},
			},
		},
	})
}
