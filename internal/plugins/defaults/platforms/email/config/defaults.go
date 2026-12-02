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
		{Key: Address, Title: "Address", About: "The email address of the mailbox that the agent reads and answers from.", Default: "",
			Env: []string{"EMAIL_ADDRESS"}},
		{Key: Password, Title: "Password", About: "The password of the mailbox.",
			Help: "Most providers ask for an app password here rather than the one you sign in with.", Default: "", Secret: true,
			Env: []string{"EMAIL_PASSWORD"}},
		{Key: IMAPHost, Title: "Incoming server", About: "The server that mail is read from.", Help: "Such as imap.gmail.com.", Default: "",
			Env: []string{"EMAIL_IMAP_HOST"}},
		{Key: SMTPHost, Title: "Outgoing server", About: "The server that mail is sent through.", Help: "Such as smtp.gmail.com.", Default: "",
			Env: []string{"EMAIL_SMTP_HOST"}},
	}
	settings = append(settings, gatewayconfig.Common(Name, "Email", gatewayconfig.Has{Tier: gatewayconfig.TierMinimal})...)
	settings = append(settings,
		config.Setting{Key: DisplayName, Title: "Sender name", About: "The name shown beside the address on the mail that is sent.",
			Default: "", Zero: "The address alone", Env: []string{"EMAIL_DISPLAY_NAME"}},
		config.Setting{Key: Poll, Title: "Check every", About: "How often the mailbox is looked at for new mail.", Default: 15 * time.Second,
			Min: config.Bound(5 * time.Second), Env: []string{"EMAIL_POLL_INTERVAL"}},
		config.Setting{Key: IMAPPort, Title: "Incoming port", About: "The port of the server that mail is read from.",
			Help: "With automatic encryption, port 993 is encrypted from the start and any other port once connected.", Default: 993,
			Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535), Env: []string{"EMAIL_IMAP_PORT"}, Advanced: true},
		config.Setting{Key: SMTPPort, Title: "Outgoing port", About: "The port of the server that mail is sent through.",
			Help:    "With automatic encryption, port 465 is encrypted from the start and any other port, such as 587, once connected.",
			Default: 587, Counts: config.Plain, Least: config.Num(1), Most: config.Num(65535), Env: []string{"EMAIL_SMTP_PORT"},
			Advanced: true},
		config.Setting{Key: IMAPSecurity, Title: "Incoming encryption",
			About: "How the connection to the server that mail is read from is encrypted.", Default: Automatic,
			Env: []string{"EMAIL_IMAP_SECURITY"}, Options: security(), Advanced: true},
		config.Setting{Key: SMTPSecurity, Title: "Outgoing encryption",
			About:   "How the connection to the server that mail is sent through is encrypted.",
			Help:    "With automatic encryption, a server that can't encrypt is sent no password unless it is this computer.",
			Default: Automatic, Env: []string{"EMAIL_SMTP_SECURITY"}, Options: security(), Advanced: true},
		config.Setting{Key: IMAPVerify, Title: "Check incoming certificate",
			About: "Check the certificate of the server that mail is read from.",
			Help:  "Turn it off only for a server you run yourself, such as a bridge on this computer.", Default: true,
			Env: []string{"EMAIL_IMAP_TLS_VERIFY"}, Advanced: true},
		config.Setting{Key: SMTPVerify, Title: "Check outgoing certificate",
			About: "Check the certificate of the server that mail is sent through.",
			Help:  "Turn it off only for a server you run yourself, such as a bridge on this computer.", Default: true,
			Env: []string{"EMAIL_SMTP_TLS_VERIFY"}, Advanced: true},
		config.Setting{Key: SkipFiles, Title: "Skip files", About: "Leave out the files that incoming mail carries.", Default: false,
			Env: []string{"EMAIL_SKIP_ATTACHMENTS"}, Advanced: true},
		config.Setting{Key: Confirmed, Title: "Confirmed senders only", About: "Read only mail whose sender your mail server confirmed.",
			Help: "Off trusts the From line of a mail, which anyone can forge. Your mail server confirms senders in the " +
				"Authentication-Results line it adds to each mail it takes.", Default: true,
			Env: []string{"EMAIL_REQUIRE_AUTHENTICATED_SENDER"}, Advanced: true},
		config.Setting{Key: ServerID, Title: "Mail server ID",
			About:   "The name your mail server signs the sender checks it adds to mail with.",
			Help:    "The authserv-id that starts the top Authentication-Results line of a mail you received, such as mx.google.com.",
			Default: "", Zero: "None", Env: []string{"EMAIL_AUTHSERV_ID"}, Advanced: true},
	)
	cfg.Register(config.Sections{{
		Key:      Key,
		Parent:   gatewayconfig.Key,
		Title:    "Email",
		About:    "A mailbox the agent reads and answers",
		Order:    100,
		Settings: slices.Concat(settings, access.Settings(Key, Shape)),
	}})
}

// Ways the connection to a mail server can be encrypted
func security() func() []config.Option {
	return config.Options(
		config.Option{Value: Automatic, Title: "Automatic", About: "By the port: from the start on 993 and 465, else once connected"},
		config.Option{Value: TLS, Title: "TLS", About: "Encrypted from the first byte"},
		config.Option{Value: StartTLS, Title: "STARTTLS", About: "Starts plain, then switches to encryption"},
		config.Option{Value: Unencrypted, Title: "None", About: "No encryption, for a server on this computer or network"},
	)
}
