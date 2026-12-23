package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on email sessions.
const Name = "email"

// Configuration keys for the email plugin.
const (
	Key = gatewayconfig.Key + "." + Name
	// Mailbox email address and login password.
	Address  = Key + ".address"
	Password = Key + ".password"
	// IMAP (incoming) and SMTP (outgoing) server hostnames and ports.
	IMAPHost = Key + ".imap_host"
	IMAPPort = Key + ".imap_port"
	SMTPHost = Key + ".smtp_host"
	SMTPPort = Key + ".smtp_port"
	// Transport security mode and TLS certificate verification flags.
	IMAPSecurity = Key + ".imap_security"
	SMTPSecurity = Key + ".smtp_security"
	IMAPVerify   = Key + ".imap_tls_verify"
	SMTPVerify   = Key + ".smtp_tls_verify"
	// Interval between IMAP polls for new mail.
	Poll = Key + ".poll_interval"
	// Optional display name used in the From header on outgoing mail.
	DisplayName = Key + ".display_name"
	// Skip downloading and attaching inbound mail attachments when true.
	SkipFiles = Key + ".skip_attachments"
	// Require Authentication-Results verification against ServerID before processing mail.
	Confirmed = Key + ".require_authenticated_sender"
	ServerID  = Key + ".authserv_id"
)

// Transport encryption modes for mail server connections.
const (
	// Automatic uses implicit TLS on standard encrypted ports and STARTTLS elsewhere (except localhost).
	Automatic = "auto"
	// TLS uses implicit TLS from the start of the connection.
	TLS = "tls"
	// StartTLS upgrades a plain connection to TLS via STARTTLS.
	StartTLS = "starttls"
	// Unencrypted disables TLS (intended only for local mail servers).
	Unencrypted = "plain"
)
