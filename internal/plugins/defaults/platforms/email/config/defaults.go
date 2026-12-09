package config

import (
	"slices"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// What of access email has: direct chats alone, with people known by their addresses. A stranger's mail is left unanswered, as an answer
// to whoever writes would answer every piece of junk
var Shape = access.Shape{Env: "EMAIL", ID: "an email address", Strangers: accessconfig.Ignore}

func Register(cfg *config.Config) {
	settings := []config.Setting{
		{Key: Address, Title: "Address", About: "Mailbox address for incoming messages and replies.", Default: "",
			Env: []string{"EMAIL_ADDRESS"}, Private: true},
		{Key: Password, Title: "Password", About: "Mailbox password.",
			Help: "Most providers require an app password.", Default: "", Secret: true,
			Env: []string{"EMAIL_PASSWORD"}},
		{Key: IMAPHost, Title: "Incoming server", About: "IMAP server for incoming mail.", Default: "",
			Env: []string{"EMAIL_IMAP_HOST"}, Private: true},
		{Key: SMTPHost, Title: "Outgoing server", About: "SMTP server for outgoing mail.", Default: "",
			Env: []string{"EMAIL_SMTP_HOST"}, Private: true},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Email", gatewayconfig.Has{Tier: gatewayconfig.TierMinimal})...)
	settings = append(settings,
		config.Setting{Key: DisplayName, Title: "Sender name", About: "Name displayed on outgoing mail.",
			Default: "", Empty: true, Env: []string{"EMAIL_DISPLAY_NAME"}},
		config.Setting{Key: Poll, Title: "Check interval", About: "How often to check for new mail.", Default: 15 * time.Second,
			Min: config.Bound(5 * time.Second), Env: []string{"EMAIL_POLL_INTERVAL"}},
		config.Setting{Key: IMAPPort, Title: "Incoming port", About: "IMAP server port.",
			Help: "Automatic uses TLS on port 993 and STARTTLS on other ports.", Default: 993,
			Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535), Env: []string{"EMAIL_IMAP_PORT"}, Advanced: true},
		config.Setting{Key: SMTPPort, Title: "Outgoing port", About: "SMTP server port.",
			Help:    "Automatic uses TLS on port 465 and STARTTLS on other ports.",
			Default: 587, Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535), Env: []string{"EMAIL_SMTP_PORT"},
			Advanced: true},
		config.Setting{Key: IMAPSecurity, Title: "Incoming encryption",
			About: "Encryption method for IMAP connections.", Default: Automatic,
			Env: []string{"EMAIL_IMAP_SECURITY"}, Options: security(), Advanced: true},
		config.Setting{Key: SMTPSecurity, Title: "Outgoing encryption",
			About:   "Encryption method for SMTP connections.",
			Help:    "Automatic sends passwords only over encrypted connections, except to localhost.",
			Default: Automatic, Env: []string{"EMAIL_SMTP_SECURITY"}, Options: security(), Advanced: true},
		config.Setting{Key: IMAPVerify, Title: "Verify IMAP certificate",
			About: "Verify the IMAP server's TLS certificate.",
			Help:  "Disable only for a server you control.", Default: true,
			Env: []string{"EMAIL_IMAP_TLS_VERIFY"}, Advanced: true},
		config.Setting{Key: SMTPVerify, Title: "Verify SMTP certificate",
			About: "Verify the SMTP server's TLS certificate.",
			Help:  "Disable only for a server you control.", Default: true,
			Env: []string{"EMAIL_SMTP_TLS_VERIFY"}, Advanced: true},
		config.Setting{Key: SkipFiles, Title: "Ignore attachments", About: "Skip attachments in incoming mail.", Default: false,
			Env: []string{"EMAIL_SKIP_ATTACHMENTS"}, Advanced: true},
		config.Setting{Key: Confirmed, Title: "Verify senders", About: "Only process mail with an authenticated sender.",
			Help: "Uses the Authentication-Results header added by your mail server. Disable to trust the From header, which can be forged.", Default: true,
			Env: []string{"EMAIL_REQUIRE_AUTHENTICATED_SENDER"}, Advanced: true},
		config.Setting{Key: ServerID, Title: "Mail server ID",
			About:   "Server ID to trust in sender authentication results.",
			Help:    "Use the authserv-id at the start of the top Authentication-Results header in received mail.",
			Default: "", Empty: true, Env: []string{"EMAIL_AUTHSERV_ID"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Email",
		About:    "Email access for the agent",
		Order:    100,
		Settings: gatewayconfig.Private(slices.Concat(settings, access.Settings(Key, Shape))),
	}})
}

// Ways the connection to a mail server can be encrypted
func security() func() []config.Option {
	return config.Options(
		config.Option{Value: Automatic, Title: "Automatic", About: "TLS on ports 993 and 465; STARTTLS otherwise"},
		config.Option{Value: TLS, Title: "TLS", About: "Encrypt the entire connection"},
		config.Option{Value: StartTLS, Title: "STARTTLS", About: "Upgrade the connection to TLS"},
		config.Option{Value: Unencrypted, Title: "None", About: "Unencrypted connection to a local server"},
	)
}
