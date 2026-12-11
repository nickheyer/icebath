package gateway

import "strings"

// Wording that says the message itself was refused (too long, or formatting the service could not parse), which is read first: the chat
// is still there.
var messageWording = []string{"message_too_long", "too long", "can't parse entities", "cant parse entities", "can't find end",
	"unsupported start tag"}

// Wording of a service's own refusal that says the bot lost the whole chat: it was blocked, removed or never let in.
var lostChatWording = []string{"forbidden", "bot was blocked", "blocked by the user", "user is deactivated", "not enough rights",
	"have no rights", "not a member"}

// Wording that says the chat itself was not found, and wording that says only a thread, topic or message inside a live chat was.
var (
	chatMissingWording   = []string{"chat not found"}
	insideMissingWording = []string{"message to edit not found", "message to reply not found", "thread not found", "topic_deleted",
		"message_id_invalid"}
)

// RefuseReason marks err, a refusal whose only detail is the service's own wording, as permanent, and as gone (RefuseGone) when that
// wording says the bot lost the whole chat or the chat itself was not found. A refused message (too long, unparsable formatting) and a
// missing thread, topic or message inside a chat leave the chat reachable, and win when both are said. Adapters whose service answers
// with typed codes call RefuseGone directly. Returns nil when err is nil.
func RefuseReason(err error) error {
	if err == nil {
		return nil
	}
	said := strings.ToLower(err.Error())
	saysAny := func(words []string) bool {
		for _, word := range words {
			if strings.Contains(said, word) {
				return true
			}
		}
		return false
	}
	malformed := saysAny(messageWording) || strings.Contains(said, "entity") && strings.Contains(said, "parse") ||
		strings.Contains(said, "bad request") && strings.Contains(said, "entit")
	if !malformed && (saysAny(lostChatWording) || saysAny(chatMissingWording) && !saysAny(insideMissingWording)) {
		return RefuseGone(err)
	}
	return Refuse(err)
}
