package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "email"

// Settings each profile has for its mailbox
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of the mailbox, which mail is sent from, and its password
	Address  = Key + ".address"
	Password = Key + ".password"
	// Server mail is read from over IMAP, and the one it is sent through over SMTP, each with its port
	IMAPHost = Key + ".imap_host"
	IMAPPort = Key + ".imap_port"
	SMTPHost = Key + ".smtp_host"
	SMTPPort = Key + ".smtp_port"
	// How the connection to each server is encrypted, and whether the certificate the server shows is checked
	IMAPSecurity = Key + ".imap_security"
	SMTPSecurity = Key + ".smtp_security"
	IMAPVerify   = Key + ".imap_tls_verify"
	SMTPVerify   = Key + ".smtp_tls_verify"
	// How often the mailbox is looked at for new mail
	Poll = Key + ".poll_interval"
	// Name shown beside the address on the mail that is sent
	DisplayName = Key + ".display_name"
	// The files mail carries are left out
	SkipFiles = Key + ".skip_attachments"
	// Only mail whose sender the server mail arrives at confirmed is read, and the name that server signs its confirmations with
	Confirmed = Key + ".require_authenticated_sender"
	ServerID  = Key + ".authserv_id"
)

// How a connection to a mail server is encrypted
const (
	// By the port: from the start on the port that is encrypted so, otherwise once connected unless the server is this computer
	Automatic = "auto"
	// From the start
	TLS = "tls"
	// Once connected, the server asked to switch to encryption
	StartTLS = "starttls"
	// Not at all
	Unencrypted = "plain"
)
