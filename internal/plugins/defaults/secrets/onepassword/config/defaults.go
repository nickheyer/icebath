package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/onepassword/v1/onepasswordv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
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
				{Key: Enabled, Title: "Enabled", About: "Load API keys and other variables from 1Password.", Default: false, Custom: true,
					Domain: &config.Domain{
						Domain:   "secrets",
						Service:  secretsv1connect.SecretServiceName,
						RPCs:     []string{"Sources", "Switch", "Reload", "Preview"},
						Resource: Name,
						Label:    "Secrets",
					}},
				{Key: References, Title: "Variables", About: "Map environment variables to 1Password secret references.",
					Default: map[string]any{}, Custom: true, Domain: &config.Domain{
						Domain:   "secrets",
						Service:  secretsv1connect.SecretServiceName,
						RPCs:     []string{"Sources", "Bind", "Unbind"},
						Resource: Name,
						Label:    "Secrets",
					}, Entry: &config.Entry{Noun: "variable", Name: "Variable", Fields: []config.Setting{
						{Title: "Reference", About: "1Password reference for this value.", Default: "",
							Starts: []string{"op://"}},
					}}},
				{Key: Account, Title: "Account", About: "1Password account to use.", Default: "",
					Empty: true, Picks: Accounts, Custom: true, Domain: &config.Domain{
						Domain:   "secrets",
						Service:  onepasswordv1connect.OnePasswordServiceName,
						RPCs:     []string{"State", "Accounts", "Setup"},
						Resource: Name,
						Label:    "Secrets",
					}},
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
					Default: true, Custom: true, Domain: &config.Domain{
						Domain:   "vault",
						Service:  vaultv1connect.VaultServiceName,
						RPCs:     []string{"List", "SetSource", "Unlock", "Lock"},
						Resource: Name,
						Label:    "Vault",
					}},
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
