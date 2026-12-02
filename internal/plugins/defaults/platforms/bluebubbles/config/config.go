package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "bluebubbles"

// Settings each profile has for iMessage through a BlueBubbles server
const (
	Key = gatewayconfig.Key + "." + Name
	// Address of the server on the Mac, and its password
	ServerURL = Key + ".server_url"
	Password  = Key + ".password"
	// Address and port of this computer the server's posts are taken on, the path of the address, and the address the server reaches
	// that one at when it is not this computer's own
	WebhookListen = Key + ".webhook_listen"
	WebhookPath   = Key + ".webhook_path"
	WebhookURL    = Key + ".webhook_url"
	// The messages that arrive are marked as read on the Mac
	ReadReceipts = Key + ".send_read_receipts"
)
