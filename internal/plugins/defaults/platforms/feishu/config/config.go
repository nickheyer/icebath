package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "feishu"

// Settings each profile has for its bot in Feishu or Lark
const (
	Key = gatewayconfig.Key + "." + Name
	// What the bot is registered as: the id of its app and the app's secret
	AppID     = Key + ".app_id"
	AppSecret = Key + ".app_secret"
	// Address of the open platform, which differs between Feishu and Lark
	Domain = Key + ".domain"
	// How the bot hears: over a socket it keeps open, or through posts Feishu sends to an address of this computer
	Connection = Key + ".connection"
	// For posts: the key they are encrypted with, the word they carry, and the address and path of this computer that takes them
	EncryptKey        = Key + ".encrypt_key"
	VerificationToken = Key + ".verification_token"
	WebhookListen     = Key + ".webhook_listen"
	WebhookPath       = Key + ".webhook_path"
	// Comments on documents that name the bot are answered, and invitations to meetings are told to the agent
	Comments = Key + ".comments"
	Meetings = Key + ".meetings"
)

// How the bot hears
const (
	Socket  = "websocket"
	Webhook = "webhook"
)

// Addresses of the open platform of Feishu and of Lark
const (
	FeishuDomain = "https://open.feishu.cn"
	LarkDomain   = "https://open.larksuite.com"
)
