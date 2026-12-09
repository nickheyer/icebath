package config

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
)

// Name of the app, which its sessions record as their source
const Name = "whatsapp"

// Settings each profile has for the WhatsApp account it is linked to as a device
const (
	Key = gatewayconfig.Key + "." + Name
	// Phone number of the account, which the code that links the device is asked for
	PhoneNumber = Key + ".phone_number"
	// Whose messages are answered: everyone's who writes to an account kept for the agent, or the user's own notes to themselves
	Mode = Key + ".mode"
	// Line put before each answer in the chat with oneself, so the agent's words tell apart from the user's own; \n in it breaks the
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
	// Build of WhatsApp Web the device presents when it links and connects, three numbers separated by dots. Empty presents the newest
	// build, looked up each time the device connects
	WebVersion = Key + ".web_version"
)

// Whose messages are answered
const (
	// The account is the agent's own: whoever writes to it is answered, as far as the profile lets them in
	ModeBot = "bot"
	// The account is the user's own: only what they write in the chat with themselves is answered
	ModeSelf = "self-chat"
)

// Heading of answers in the chat with oneself where the profile sets none of its own
const DefaultHeading = `❆ *icebath*\n────────────`

// The build of WhatsApp Web that the text of Web version pins, and whether it pins one. Text that is empty once trimmed pins none. Any
// other text is three parts of ASCII digits separated by dots, each part at most the largest number WhatsApp's sign-in carries in one,
// and anything else is refused: WhatsApp refuses a guessed build again on every try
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

// Refusal of text in Web version that is no build of WhatsApp Web
func notBuild(text string) error {
	return fmt.Errorf("Web version takes three numbers separated by dots, such as 2.3000.1023456789, and %s is not that. Clear it to use "+
		"the current build.", text)
}
