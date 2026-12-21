package config

import (
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/bitwarden/v1/bitwardenv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1/secretsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/vault/v1/vaultv1connect"
)

func Register(cfg *config.Config) {
	cfg.Register(config.Credentials{Files: []config.CredentialFile{{Path: "bws_cache.json"}, {Path: "bws_cache.enc.json"}}})
	cfg.Register(config.Sections{
		{
			Key:    Key,
			Parent: secretsconfig.Key,
			Title:  "Bitwarden",
			About:  "Load API keys from Bitwarden Secrets Manager",
			Order:  20,
			Settings: []config.Setting{
				{Key: Enabled, Title: "Enabled", About: "Load API keys and other variables from Bitwarden Secrets Manager.", Default: false,
					Custom: true, Domain: &config.Domain{
						Domain:   "secrets",
						Service:  secretsv1connect.SecretServiceName,
						RPCs:     []string{"Sources", "Switch", "Reload", "Preview"},
						Resource: Name,
						Label:    "Secrets",
					}},
				{Key: ProjectID, Title: "Project", About: "Bitwarden project ID to load secrets from.", Default: "", Custom: true,
					Domain: &config.Domain{
						Domain:   "secrets",
						Service:  bitwardenv1connect.BitwardenServiceName,
						RPCs:     []string{"State", "Projects", "Setup", "Validate"},
						Resource: Name,
						Label:    "Secrets",
					}},
				{Key: Override, Title: "Override existing", About: "Override values from your shell or keys file.", Default: true},
				{Key: TokenEnv, Title: "Token variable", About: "Environment variable containing the machine account access token.",
					Default: DefaultTokenEnv, Advanced: true},
				{Key: ServerURL, Title: "Server", About: "URL for another Bitwarden region or a self-hosted server.", Default: "", Empty: true,
					Starts: []string{"https://", "http://"}, Custom: true, Domain: &config.Domain{
						Domain:   "secrets",
						Service:  bitwardenv1connect.BitwardenServiceName,
						RPCs:     []string{"State", "Projects", "Setup"},
						Resource: Name,
						Label:    "Secrets",
					}},
				{Key: AutoInstall, Title: "Autoinstall", About: "Install the bws CLI if missing.", Default: true, Advanced: true},
				{Key: CacheTTL, Title: "Cache duration", About: "How long to cache Bitwarden secrets.", Default: 5 * time.Minute,
					Min: config.Bound(0), Advanced: true},
				{Key: Timeout, Title: "Timeout", About: "Maximum time to fetch secrets before continuing without them.", Default: 2 * time.Minute,
					Min: config.Bound(time.Second), DefaultBelow: true, Advanced: true},
			},
		},
		{
			Key:    Encrypted,
			Parent: Key,
			Title:  EncryptedTitle,
			About:  "Encrypted secrets for offline access",
			Order:  10,
			Settings: []config.Setting{
				{Key: EncryptedOn, Title: "Offline", About: "Cache secrets in encrypted storage for offline access.",
					Default: false},
				{Key: EncryptedStale, Title: "Maximum age", About: "Maximum age of the offline copy.", Default: time.Duration(0),
					Help: "Leave empty to keep the offline copy encrypted without ever reading it when Bitwarden is down.", Empty: true,
					Min: config.Bound(0)},
			},
		},
		{
			Key:    VaultKey,
			Parent: vaultconfig.Key,
			Title:  "Bitwarden",
			About:  "Website accounts from your Bitwarden vault",
			Order:  20,
			Settings: []config.Setting{
				{Key: VaultEnabled, Title: "Accounts", About: "Use Bitwarden accounts for autofill. Requires the bw CLI.",
					Default: true, Custom: true, Domain: &config.Domain{
						Domain:   "vault",
						Service:  vaultv1connect.VaultServiceName,
						RPCs:     []string{"List", "SetSource", "Unlock", "Lock"},
						Resource: Name,
						Label:    "Vault",
					}},
				{Key: VaultBinary, Title: "Program", About: "Path to the bw executable.", Default: "", Empty: true, Advanced: true,
					Path: &config.Path{Kind: config.PathProgram, Exists: true}},
			},
		},
	})
}
