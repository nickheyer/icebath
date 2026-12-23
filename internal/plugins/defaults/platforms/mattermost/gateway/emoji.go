package gateway

import (
	"fmt"
	"strings"
	"sync"

	"github.com/yuin/goldmark-emoji/definition"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
)

// Variation selector-16 stripped from Unicode emoji when matching Mattermost emoji names.
const selector = "\U0000FE0F"

// Returns the map from emoji to Mattermost reaction shortcodes.
var emojiNames = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"👀": "eyes", "✅": "white_check_mark", "❌": "x", "⏳": "hourglass_flowing_sand", "👍": "+1", "👎": "-1", "🎉": "tada",
		"🤔": "thinking", "🌀": "cyclone", "\U0000267E": "infinity", "\U00002611": "ballot_box_with_check", "\U00002714": "heavy_check_mark",
		"❎": "negative_squared_cross_mark", "1\U000020E3": "one", "2\U000020E3": "two", "3\U000020E3": "three", "4\U000020E3": "four",
		"5\U000020E3": "five", "6\U000020E3": "six", "7\U000020E3": "seven", "8\U000020E3": "eight", "9\U000020E3": "nine",
		"🔟": "keycap_ten", "\U0001F170": "a", "\U0001F171": "b", "\U00002764": "heart", "🔥": "fire", "\U000026A0": "warning", "🙏": "pray",
		"👏": "clap", "😂": "joy", "🚀": "rocket", "💯": "100", "🙂": "slightly_smiling_face", "😄": "smile", "👌": "ok_hand", "🐛": "bug",
		"📌": "pushpin", "⭐": "star", "🤖": "robot", "👋": "wave", "💡": "bulb", "🎯": "dart",
	}
})

// Reverse lookup table from Mattermost reaction shortcodes (including aliases) to Unicode emoji.
var emojiByName = sync.OnceValue(func() map[string]string {
	out := map[string]string{"thumbsup": "👍", "thumbsdown": "👎", "thinking_face": "🤔"}
	for emoji, name := range emojiNames() {
		out[name] = emoji
	}
	return out
})

// Matches shortcode syntax with optional surrounding colons.
var emojiWritten = lazyRegexp(`^:?([a-z0-9_+-]+):?$`)

// named returns the Mattermost emoji shortcode for an emoji character or :shortcode: string.
func named(emoji string) (string, bool) {
	if name, ok := emojiNames()[strings.ReplaceAll(emoji, selector, "")]; ok {
		return name, true
	}
	if written := emojiWritten().FindStringSubmatch(strings.ToLower(strings.TrimSpace(emoji))); written != nil {
		return written[1], true
	}
	return "", false
}

// emojiOf returns the Unicode emoji for a Mattermost reaction name, falling back to :name: for custom emoji.
func emojiOf(name string) string {
	if emoji, ok := emojiByName()[name]; ok {
		return emoji
	}
	if known, ok := definition.Github().Get(name); ok && known.IsUnicode() {
		return string(known.Unicode)
	}
	return ":" + name + ":"
}

// unnamed returns a permanent refusal error for emoji without a known Mattermost shortcode.
func unnamed(emoji string) error {
	return gateway.Refuse(fmt.Errorf("Unknown Mattermost emoji name for %s; pass the emoji name instead (for example, thumbsup).", emoji))
}
