package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded in session metadata.
const Name = "bluebubbles"

// BlueBubbles platform configuration keys.
const (
	Key = gatewayconfig.Key + "." + Name
	// BlueBubbles server URL and authentication password.
	ServerURL = Key + ".server_url"
	Password  = Key + ".password"
	// Webhook listener address, URL path, and external callback URL.
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	WebhookURL    = Key + ".webhook_url"
	// Whether to mark incoming messages as read on the Mac.
	ReadReceipts = Key + ".send_read_receipts"
)

// wakeWords returns the mention patterns iMessage uses until others are configured: iMessage has no bot mention of its own, so a
// group message or a spoken voice memo names the bot by these words.
func wakeWords() []string {
	return []string{`(^|[^\w@])@?icebath\s+agent\b[,:\-]?`, `(^|[^\w@])@?icebath\b[,:\-]?`}
}
