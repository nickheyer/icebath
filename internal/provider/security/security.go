package security

import (
	"cmp"
	"context"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

type checks struct {
	providers *provider.Registry
}

// Register adds provider transport and credential security checks.
func Register(host *security.Security, providers *provider.Registry) {
	host.Register(checks{providers: providers})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "provider.connections", Title: "Provider transport security", Run: c.connections},
		{Name: "provider.header_secrets", Title: "Secrets in provider headers", Run: c.secrets}}
}

// secrets flags plaintext credentials written directly in provider headers or query parameters.
func (c checks) secrets(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, instance := range c.providers.Every(cfg) {
		name := cmp.Or(instance.Spec.DisplayName, instance.ID)
		for _, table := range []struct{ key, title, noun string }{{providerconfig.ExtraHeaders, "Headers", "header"},
			{providerconfig.ExtraQuery, "Query", "parameter"}} {
			written, _ := instance.Settings.Written(table.key).(map[string]any)
			for entry, value := range written {
				text := strings.TrimSpace(cast.ToString(value))
				if text == "" || strings.Contains(text, "${") {
					continue
				}
				named := redact.SecretName(strings.ReplaceAll(entry, "-", "_")) || provider.Controlled(entry, true) && !provider.Controlled(entry, false)
				if !named && !redact.Holds(text) {
					continue
				}
				out = append(out, security.Finding{Key: instance.ID + "/" + table.key + "/" + entry, Severity: security.High,
					Title: "The " + table.noun + " " + entry + " on " + name + " stores a secret in the settings file",
					About: "The value is stored in plain text in the settings file, exposing it to anyone reading the file, backups, or reports.",
					Fix: "Store the value in the vault or the profile's .env file, then reference it as ${NAME} under " +
						table.title + " for " + name + " in /providers."})
			}
		}
	}
	return out, nil
}

// connections flags unencrypted HTTP endpoints and disabled TLS certificate verification.
func (c checks) connections(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, instance := range c.providers.Every(cfg) {
		name := cmp.Or(instance.Spec.DisplayName, instance.ID)
		later := ""
		if instance.Disabled {
			later = " " + name + " is currently disabled, so this applies once enabled."
		}
		keyed := false
		for _, account := range instance.Accounts {
			held := instance.Settings.View(providerconfig.Accounts).View(account).Within()
			if held.GetString(providerconfig.APIKeyField) != "" || held.GetString(providerconfig.KeyEnv) != "" {
				keyed = true
			}
		}
		if security.Cleartext(instance.Spec.BaseURL) {
			finding := security.Finding{Key: instance.ID + "/plain", Severity: security.Medium,
				Title: "Requests to " + name + " are sent unencrypted",
				About: "Its address (" + security.Shown(instance.Address.As) + ") uses plain HTTP on a remote host, allowing prompts, files, and " +
					"replies to be read or modified in transit.",
				Fix: "Set an https:// address with /providers address " + instance.ID + " https://..., or connect through an SSH tunnel to " +
					"127.0.0.1."}
			if keyed {
				finding.Severity = security.High
				finding.Title = "The " + name + " API key is sent unencrypted"
				finding.About = strings.Replace(finding.About, "prompts, files", "API key, prompts, files", 1)
			}
			finding.About += later
			out = append(out, finding)
		}
		if instance.Settings.Exists() && instance.Settings.Stored(providerconfig.VerifyTLS) != nil &&
			!instance.Settings.GetBool(providerconfig.VerifyTLS) {
			settings := instance.Settings
			out = append(out, security.Finding{Key: instance.ID + "/certificate", Severity: security.High,
				Title: "TLS certificate verification is disabled for " + name,
				About: "Verify certificate is off for " + name + ", allowing man-in-the-middle interception of API keys, prompts, and " +
					"replies." + later,
				Fix: "Enable Verify certificate for " + name + " in /providers, and set CA certificate if using a private " +
					"authority.",
				Repairs: "Enables Verify certificate for " + name + ".",
				Repair: func(context.Context) (string, error) {
					if err := settings.Set(providerconfig.VerifyTLS, true); err != nil {
						return "", err
					}
					return "TLS certificate verification is now enabled for " + name + ".", nil
				}})
		}
	}
	return out, nil
}
