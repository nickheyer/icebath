package security

import (
	"context"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	emailconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/platforms/email/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

type checks struct{}

// What makes the mailbox of a profile unsafe: its password or mail sent where others read them, servers whose certificate is not checked,
// and senders taken at the word of the From line, which anyone forges
func Register(registry *security.Registry) {
	registry.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "email.servers", Title: "How mail servers are reached", Run: servers},
		{Name: "email.senders", Title: "Who mail is taken from", Run: senders},
	}
}

// Whether the profile has a mailbox set up and turned on
func mailbox(cfg *config.Config) bool {
	return cfg.GetBool(gatewayconfig.Enabled(emailconfig.Name)) && strings.TrimSpace(cfg.GetString(emailconfig.Address)) != "" &&
		strings.TrimSpace(cfg.GetString(emailconfig.IMAPHost)) != ""
}

// Servers of the mailbox on another computer reached unencrypted, or with their certificate unchecked: the password of the mailbox and
// the mail the agent reads and writes can be read and changed on the way
func servers(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !mailbox(cfg) {
		return nil, nil
	}
	sides := []struct{ key, title, host, security, verify, securityTitle, verifyTitle string }{
		{"incoming", "the server mail is read from", emailconfig.IMAPHost, emailconfig.IMAPSecurity, emailconfig.IMAPVerify,
			"Incoming encryption", "Check incoming certificate"},
		{"outgoing", "the server mail is sent through", emailconfig.SMTPHost, emailconfig.SMTPSecurity, emailconfig.SMTPVerify,
			"Outgoing encryption", "Check outgoing certificate"},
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
				Title: "The mailbox reaches " + side.title + " unencrypted",
				About: host + " is reached with no encryption, so the password of the mailbox and every mail the agent reads or writes " +
					"crosses the network where others on it read them.",
				Fix:     "Set " + title + " to Automatic or TLS in the settings of Email.",
				Repairs: "Sets " + title + " to Automatic.",
				Repair: func(context.Context) (string, error) {
					if err := cfg.Set(key, emailconfig.Automatic); err != nil {
						return "", err
					}
					return title + " is Automatic now.", nil
				}})
		}
		if !cfg.GetBool(side.verify) {
			key, title := side.verify, side.verifyTitle
			out = append(out, security.Finding{Key: side.key + "/certificate", Severity: security.High,
				Title: "The certificate of " + side.title + " is not checked",
				About: "Anyone between this computer and " + host + " can pass for it, read the password of the mailbox and read and change the " +
					"mail.",
				Fix:     "Turn " + title + " on in the settings of Email.",
				Repairs: "Turns " + title + " on.",
				Repair: func(context.Context) (string, error) {
					if err := cfg.Set(key, true); err != nil {
						return "", err
					}
					return title + " is on now.", nil
				}})
		}
	}
	return out, nil
}

// Whether mail is taken from whoever its From line names: anyone can write the address of a person let in there and drive the agent as
// them
func senders(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	if !mailbox(cfg) || cfg.GetBool(emailconfig.Confirmed) {
		return nil, nil
	}
	return []security.Finding{{Severity: security.High, Title: "Mail is taken from whoever its From line names",
		About: "Confirmed senders only is off, so anyone can send a mail that says it is from a person let in, and the agent answers it " +
			"and does what it asks as if that person wrote.",
		Fix:     "Turn Confirmed senders only on in the settings of Email.",
		Repairs: "Turns Confirmed senders only on.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(emailconfig.Confirmed, true); err != nil {
				return "", err
			}
			return "Only mail whose sender your mail server confirmed is read now.", nil
		}}}, nil
}
