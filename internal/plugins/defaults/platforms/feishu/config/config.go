package config

import gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"

// Name is the platform identifier recorded on Feishu sessions.
const Name = "feishu"

// Configuration keys for the Feishu/Lark plugin.
const (
	Key = gatewayconfig.Key + "." + Name
	// Feishu/Lark app credentials.
	AppID     = Key + ".app_id"
	AppSecret = Key + ".app_secret"
	// Open platform API base URL (Feishu vs. Lark).
	Domain = Key + ".domain"
	// Event delivery mode: persistent WebSocket or HTTP webhook.
	Connection = Key + ".connection"
	// Webhook decryption key, verification token, bind address, and URL path.
	EncryptKey        = Key + ".encrypt_key"
	VerificationToken = Key + ".verification_token"
	WebhookListen     = Key + ".webhook_listen"
	WebhookPath       = Key + ".webhook_path"
	// Enable handling of document comment mentions and meeting invitations.
	Comments = Key + ".comments"
	Meetings = Key + ".meetings"
)

// Event connection modes.
const (
	Socket  = "websocket"
	Webhook = "webhook"
)

// Default open platform base URLs for Feishu and Lark.
const (
	FeishuDomain = "https://open.feishu.cn"
	LarkDomain   = "https://open.larksuite.com"
)
