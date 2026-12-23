package policy

import (
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// mention matches an @handle reference.
var mention = compiled(`(?i)@([A-Za-z0-9][A-Za-z0-9._:-]*)`)

// Reserved returns the handles that address every room member at once, which no member can take.
func Reserved() []string {
	return []string{"all", "everyone"}
}

// everyone indexes the reserved handles.
var everyone = sync.OnceValue(func() map[string]bool {
	out := map[string]bool{}
	for _, handle := range Reserved() {
		out[handle] = true
	}
	return out
})

// pass matches a "(pass)" reply with optional parentheses, trailing period, and surrounding whitespace.
var pass = compiled(`(?i)^\(?[\s\x{0b}\x{1c}-\x{1f}\x{85}\pZ]*pass[\s\x{0b}\x{1c}-\x{1f}\x{85}\pZ]*\)?\.?$`)

// Passed reports whether text is empty or a pass token.
func Passed(text string) bool {
	text = strings.TrimFunc(text, blank)
	return text == "" || pass().MatchString(text)
}

// blank reports whether r is Unicode whitespace or an ASCII separator (0x1c-0x1f).
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// addressed returns roster members mentioned in texts in roster order, returning all members for @all/@everyone or when all is true and no member is mentioned.
// Trailing punctuation (._:-) is stripped when needed to match a seated handle.
func addressed(texts []string, roster []room.Member, all bool) []room.Member {
	seated := make(map[string]bool, len(roster))
	for _, member := range roster {
		seated[strings.ToLower(member.Handle)] = true
	}
	named, every := map[string]bool{}, false
	for _, text := range texts {
		for _, match := range mention().FindAllStringSubmatch(text, -1) {
			handle := strings.ToLower(match[1])
			if !everyone()[handle] && !seated[handle] {
				handle = strings.TrimRight(handle, "._:-")
			}
			switch {
			case everyone()[handle]:
				every = true
			case seated[handle]:
				named[handle] = true
			}
		}
	}
	if every || (all && len(named) == 0) {
		return slices.Clone(roster)
	}
	var out []room.Member
	for _, member := range roster {
		if named[strings.ToLower(member.Handle)] {
			out = append(out, member)
		}
	}
	return out
}

// unaddressed returns roster members mentioned in replies who have not posted since, in roster order.
// Mentions are resolved against the current roster, and self-mentions are ignored.
func unaddressed(replies []room.Event, members []room.Member) []room.Member {
	cited, posted := map[string]int64{}, map[string]int64{}
	for _, event := range replies {
		said, ok := event.Payload.(room.Reply)
		if !ok {
			continue
		}
		posted[said.Member] = event.Seq
		for _, member := range addressed([]string{said.Text}, members, false) {
			if member.ID != said.Member {
				cited[member.ID] = event.Seq
			}
		}
	}
	var out []room.Member
	for _, member := range members {
		if at, ok := cited[member.ID]; ok && posted[member.ID] <= at {
			out = append(out, member)
		}
	}
	return out
}

// direct reports whether the user addressed member directly (by handle, @all, or @everyone) in the opening round.
func direct(members []room.Member, asked room.Message, member room.Member, round int) bool {
	if round != 0 {
		return false
	}
	return slices.ContainsFunc(addressed([]string{asked.Text}, members, false), func(seat room.Member) bool {
		return seat.ID == member.ID
	})
}
