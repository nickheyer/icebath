package security

import (
	"context"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	emailconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

type checks struct{}

// Register registers security checks for insecure email transport and unverified sender headers.
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "email.servers", Title: "Email server security", Run: servers},
		{Name: "email.senders", Title: "Email sender verification", Run: senders},
	}
}

// mailbox reports whether email is enabled and configured with an address and IMAP host.
func mailbox(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(emailconfig.Name)) && strings.TrimSpace(cfg.GetString(emailconfig.Address)) != "" &&
		strings.TrimSpace(cfg.GetString(emailconfig.IMAPHost)) != ""
}

// servers checks for non-loopback mail servers configured without encryption or TLS certificate verification.
func servers(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !mailbox(cfg) {
		return nil, nil
	}
	sides := []struct{ key, title, host, security, verify, securityTitle, verifyTitle string }{
		{"incoming", "incoming mail server", emailconfig.IMAPHost, emailconfig.IMAPSecurity, emailconfig.IMAPVerify,
			"Incoming encryption", "Verify IMAP certificate"},
		{"outgoing", "outgoing mail server", emailconfig.SMTPHost, emailconfig.SMTPSecurity, emailconfig.SMTPVerify,
			"Outgoing encryption", "Verify SMTP certificate"},
	}
	var out []security.Finding
	for _, side := range sides {
		host := strings.TrimSpace(cfg.GetString(side.host))
		if host == "" || httpx.Loopback(host) {
			continue
		}
		if strings.ToLower(strings.TrimSpace(cfg.GetString(side.security))) == emailconfig.Unencrypted {
			key, title := side.security, side.securityTitle
			out = append(out, security.Finding{Key: side.key + "/plain", Severity: security.High,
				Title:   "Email connects to the " + side.title + " without encryption",
				About:   host + " is configured without encryption, exposing the mailbox password and email contents on the network in plain text.",
				Fix:     "Set " + title + " to Automatic or TLS in /settings email.",
				Repairs: "Sets " + title + " to Automatic.",
				Repair: func(context.Context) (string, error) {
					if err := cfg.Set(key, emailconfig.Automatic); err != nil {
						return "", err
					}
					return title + " is now set to Automatic.", nil
				}})
		}
		if !cfg.GetBool(side.verify) {
			key, title := side.verify, side.verifyTitle
			out = append(out, security.Finding{Key: side.key + "/certificate", Severity: security.High,
				Title:   "TLS certificate verification is disabled for the " + side.title,
				About:   "Anyone on the network path to " + host + " can impersonate the server and intercept credentials and email contents.",
				Fix:     "Enable " + title + " in /settings email.",
				Repairs: "Enables " + title + ".",
				Repair: func(context.Context) (string, error) {
					if err := cfg.Set(key, true); err != nil {
						return "", err
					}
					return title + " is now enabled.", nil
				}})
		}
	}
	return out, nil
}

// senders checks whether incoming email skips Authentication-Results verification and trusts forged From headers.
func senders(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !mailbox(cfg) || cfg.GetBool(emailconfig.Confirmed) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Email trusts unverified From headers",
		About:   "Verify senders is disabled, allowing anyone to spoof an allowed sender address and issue commands to the agent.",
		Fix:     "Enable Verify senders in /settings email.",
		Repairs: "Enables Verify senders.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(emailconfig.Confirmed, true); err != nil {
				return "", err
			}
			return "Verify senders is now enabled.", nil
		}}}, nil
}
