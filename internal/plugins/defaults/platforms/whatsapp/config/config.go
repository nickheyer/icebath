package config

import gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"

// Name of the app, which its sessions record as their source
const Name = "whatsapp"

// Settings each profile has for the WhatsApp account it is linked to as a device
const (
	Key = gatewayconfig.Key + "." + Name
	// Phone number of the account, which the code that links the device is asked for
	PhoneNumber = Key + ".phone_number"
	// Whose messages are answered: everyone's who writes to an account kept for the agent, or the person's own notes to themselves
	Mode = Key + ".mode"
	// Line put before each answer in the chat with oneself, so the agent's words tell apart from the person's own; \n in it breaks the
	// line
	ReplyPrefix = Key + ".reply_prefix"
	// On an account kept for the agent, what its owner types on its phone in a chat with someone let in goes to the agent too
	Owner = Key + ".forward_owner_messages"
	// Messages the agent takes up are marked as read, and voice messages as played
	ReadReceipts = Key + ".send_read_receipts"
	// Least time between two messages the account sends
	SendGap = Key + ".chunk_delay"
	// Longest sending one message may take, its file uploaded with it
	SendTimeout = Key + ".send_timeout"
	// Most characters one message holds, a longer reply going in parts
	Longest = Key + ".max_message_length"
)

// Whose messages are answered
const (
	// The account is the agent's own: whoever writes to it is answered, as far as the profile lets them in
	ModeBot = "bot"
	// The account is the person's own: only what they write in the chat with themselves is answered
	ModeSelf = "self-chat"
)

// Heading of answers in the chat with oneself where the profile sets none of its own
const DefaultHeading = `❆ *icebath*\n────────────`
