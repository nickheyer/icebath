package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
)

// Name is the platform identifier recorded on WhatsApp sessions.
const Name = "whatsapp"

// Configuration keys for the WhatsApp linked-device platform.
const (
	Key = gatewayconfig.Key + "." + Name
	// Account phone number used when requesting a device-linking code.
	PhoneNumber = Key + ".phone_number"
	// Message routing mode: bot (answer all allowed chats) or self-chat (only notes to self).
	Mode = Key + ".mode"
	// Prefix added to agent replies in self-chat mode; \n inserts a line break.
	ReplyPrefix = Key + ".reply_prefix"
	// Forward messages sent from the linked phone in bot mode to the agent.
	Owner = Key + ".forward_owner_messages"
	// Mark processed messages as read and voice messages as played.
	ReadReceipts = Key + ".send_read_receipts"
	// Minimum delay between consecutive outgoing messages.
	SendGap = Key + ".chunk_delay"
	// Maximum time allowed to send one message including media upload.
	SendTimeout = Key + ".send_timeout"
	// Maximum characters per outgoing message before splitting.
	Longest = Key + ".max_message_length"
	// Pinned WhatsApp Web version (three dot-separated integers); empty fetches the latest version on connect.
	WebVersion = Key + ".web_version"
)

// Supported WhatsApp operating modes.
const (
	// Bot mode answers allowed incoming messages.
	ModeBot = "bot"
	// Self-chat mode answers only messages written in the user's self-chat.
	ModeSelf = "self-chat"
)

// DefaultHeading is the default reply prefix in self-chat mode.
const DefaultHeading = `❆ *icebath*\n────────────`

// Version parses a pinned WhatsApp Web build (three dot-separated uint32 parts); empty text means unpinned.
func Version(text string) (build [3]uint32, pinned bool, err error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return build, false, nil
	}
	parts := strings.Split(text, ".")
	if len(parts) != len(build) {
		return [3]uint32{}, false, notBuild(text)
	}
	for i, part := range parts {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			return [3]uint32{}, false, notBuild(text)
		}
		number, overflow := strconv.ParseUint(part, 10, 64)
		if overflow != nil || number > math.MaxUint32 {
			return [3]uint32{}, false, notBuild(text)
		}
		build[i] = uint32(number)
	}
	return build, true, nil
}

// notBuild returns a validation error for an invalid WhatsApp Web version string.
func notBuild(text string) error {
	return fmt.Errorf("Web version must be three dot-separated numbers such as 2.3000.1023456789, not %s. Clear it to use "+
		"the current build.", text)
}
