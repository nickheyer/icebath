package security

import (
	"cmp"
	"context"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/tools/redact"
)

type checks struct {
	providers *provider.Registry
}

// How the model providers of a profile are reached: unencrypted over a network, or with the certificate of their server unchecked
func Register(host *security.Security, providers *provider.Registry) {
	host.Register(checks{providers: providers})
}

func (c checks) Checks(*config.Config) []security.Check {
	return []security.Check{{Name: "provider.connections", Title: "How providers are reached", Run: c.connections},
		{Name: "provider.header_secrets", Title: "Secrets in provider headers", Run: c.secrets}}
}

// Headers and query parameters of a provider written in the settings file with a secret in them: one whose name says it holds a secret,
// such as Authorization or X-Api-Key, or whose value has the shape of a credential the redaction knows, such as a key, a token or a
// password in an address. Anyone who reads the settings file, a backup of it or a report that shows it, reads the secret too. One written
// as ${NAME} is kept in the vault or the profile's .env and is fine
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
					Title: "The " + table.noun + " " + entry + " of " + name + " keeps a secret in the settings file",
					About: "Its value is stored in plain text in the settings file, so anyone who reads that file, a backup or a report that shows " +
						"it can read the secret.",
					Fix: "Keep the value in the vault or in the profile's .env under a name of your choosing, then write ${NAME} as the value of " +
						table.title + " of " + name + " in /providers."})
			}
		}
	}
	return out, nil
}

// Whether a provider of the profile is reached over plain HTTP on another computer, or with the certificate of its server unchecked: what
// is sent, prompts and keys alike, can then be read or changed on the way. A provider turned off is reached so once it is turned on
func (c checks) connections(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	var out []security.Finding
	for _, instance := range c.providers.Every(cfg) {
		name := cmp.Or(instance.Spec.DisplayName, instance.ID)
		later := ""
		if instance.Disabled {
			later = " " + name + " is turned off, so this holds from the moment it is turned on."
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
				Title: "Requests to " + name + " cross the network unencrypted",
				About: "Its address, " + security.Shown(instance.Address.As) + ", is plain HTTP on another computer, so the prompts, files and " +
					"agent replies can be read and changed in transit by others on that network.",
				Fix: "Give " + name + " an address that starts with https in /providers, or reach it through an SSH tunnel to its own 127.0.0.1."}
			if keyed {
				finding.Severity = security.High
				finding.Title = "The " + name + " key crosses the network unencrypted"
				finding.About = strings.Replace(finding.About, "the prompts, files", "its key and the prompts, files", 1)
			}
			finding.About += later
			out = append(out, finding)
		}
		if instance.Settings.Exists() && instance.Settings.Stored(providerconfig.VerifyTLS) != nil &&
			!instance.Settings.GetBool(providerconfig.VerifyTLS) {
			settings := instance.Settings
			out = append(out, security.Finding{Key: instance.ID + "/certificate", Severity: security.High,
				Title: "The " + name + " certificate is not checked",
				About: "Check certificate is off for " + name + ", so anyone between this computer and its server can pass for it and read " +
					"its key, the prompts and the replies." + later,
				Fix: "Turn Check certificate on for " + name + " in /providers, and give the authority that signed its certificate in CA " +
					"certificate when it is one of your own.",
				Repairs: "Turns Check certificate on for " + name + ".",
				Repair: func(context.Context) (string, error) {
					if err := settings.Set(providerconfig.VerifyTLS, true); err != nil {
						return "", err
					}
					return "The " + name + " certificate is checked now.", nil
				}})
		}
	}
	return out, nil
}
