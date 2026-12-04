package gateway

import (
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/yuin/goldmark-emoji/definition"

	"github.com/nickheyer/icebath/v2/internal/gateway"
)

// The mark that asks for the coloured form of an emoji, which the names of Mattermost leave out
const selector = "\U0000FE0F"

// Names Mattermost knows emoji by: those the host marks posts with and answers its prompts with, the keycaps that answer a question by
// the place of a choice, and others people often set
var emojiNames = map[string]string{
	"👀": "eyes", "✅": "white_check_mark", "❌": "x", "⏳": "hourglass_flowing_sand", "👍": "+1", "👎": "-1", "🎉": "tada",
	"🤔": "thinking", "🌀": "cyclone", "\U0000267E": "infinity", "\U00002611": "ballot_box_with_check", "\U00002714": "heavy_check_mark",
	"❎": "negative_squared_cross_mark", "1\U000020E3": "one", "2\U000020E3": "two", "3\U000020E3": "three", "4\U000020E3": "four",
	"5\U000020E3": "five", "6\U000020E3": "six", "7\U000020E3": "seven", "8\U000020E3": "eight", "9\U000020E3": "nine",
	"🔟": "keycap_ten", "\U0001F170": "a", "\U0001F171": "b", "\U00002764": "heart", "🔥": "fire", "\U000026A0": "warning", "🙏": "pray",
	"👏": "clap", "😂": "joy", "🚀": "rocket", "💯": "100", "🙂": "slightly_smiling_face", "😄": "smile", "👌": "ok_hand", "🐛": "bug",
	"📌": "pushpin", "⭐": "star", "🤖": "robot", "👋": "wave", "💡": "bulb", "🎯": "dart",
}

// The emoji of each name above, with the other names Mattermost gives some of them
var emojiByName = sync.OnceValue(func() map[string]string {
	out := map[string]string{"thumbsup": "👍", "thumbsdown": "👎", "thinking_face": "🤔"}
	for emoji, name := range emojiNames {
		out[name] = emoji
	}
	return out
})

// What an emoji is written as when it is written by its name, with or without the colons around it
var emojiWritten = regexp.MustCompile(`^:?([a-z0-9_+-]+):?$`)

// The name Mattermost knows an emoji by: the one of the emoji named here, or the name itself when the emoji is written as one
func named(emoji string) (string, bool) {
	if name, ok := emojiNames[strings.ReplaceAll(emoji, selector, "")]; ok {
		return name, true
	}
	if written := emojiWritten.FindStringSubmatch(strings.ToLower(strings.TrimSpace(emoji))); written != nil {
		return written[1], true
	}
	return "", false
}

// The emoji Mattermost names so: one named here, otherwise the one GitHub gives the name, which the names of Mattermost mostly are,
// otherwise the name between colons, as Mattermost writes an emoji of the server's own
func emojiOf(name string) string {
	if emoji, ok := emojiByName()[name]; ok {
		return emoji
	}
	if known, ok := definition.Github().Get(name); ok && known.IsUnicode() {
		return string(known.Unicode)
	}
	return ":" + name + ":"
}

// Why a message can't be marked with an emoji Mattermost has no name for here
func unnamed(emoji string) error {
	return gateway.Refuse(fmt.Errorf("Mattermost marks messages with emoji it knows by name, and no name is known here for %s. Write its name, "+
		"such as thumbsup.", emoji))
}
