package policy

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// A member addressed by its handle after an @, whatever its case
var mention = regexp.MustCompile(`(?i)@([A-Za-z0-9][A-Za-z0-9._:-]*)`)

// Handles that address every member at once, which no member may take
var everyone = map[string]bool{"all": true, "everyone": true}

// A reply that passes: the word pass, in parentheses or not, with a period after it or not, whatever its case and the spaces around it
var pass = regexp.MustCompile(`(?i)^\(?[\s\x{0b}\x{1c}-\x{1f}\x{85}\pZ]*pass[\s\x{0b}\x{1c}-\x{1f}\x{85}\pZ]*\)?\.?$`)

// Whether a text is a pass: nothing at all, or pass as a member writes it to say it has nothing to add
func Passed(text string) bool {
	text = strings.TrimFunc(text, blank)
	return text == "" || pass.MatchString(text)
}

// Whether the character is space around a text: white space, and the separators of files, groups, records and units
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// Members the texts address by handle, in the order the room seats them: every one for @all or @everyone, and every one when the texts
// address none and all is true. A handle with stops, colons, underscores or dashes right after it that name nobody with it, as at the end
// of a sentence, addresses its member too
func addressed(texts []string, members []room.Member, all bool) []room.Member {
	seated := make(map[string]bool, len(members))
	for _, member := range members {
		seated[strings.ToLower(member.Handle)] = true
	}
	named, every := map[string]bool{}, false
	for _, text := range texts {
		for _, match := range mention.FindAllStringSubmatch(text, -1) {
			handle := strings.ToLower(match[1])
			if !everyone[handle] && !seated[handle] {
				handle = strings.TrimRight(handle, "._:-")
			}
			switch {
			case everyone[handle]:
				every = true
			case seated[handle]:
				named[handle] = true
			}
		}
	}
	if every || (all && len(named) == 0) {
		return slices.Clone(members)
	}
	var out []room.Member
	for _, member := range members {
		if named[strings.ToLower(member.Handle)] {
			out = append(out, member)
		}
	}
	return out
}

// Members a reply of the discussion addressed that have posted nothing since, in the order the room seats them; a member addressing
// itself is not counted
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

// Whether the person addressed the member directly in the message the discussion answers, by its handle or every member with @all or
// @everyone, which makes its reply in the first round one it may not pass on
func direct(found room.Room, asked room.Message, member room.Member, round int) bool {
	if round != 0 {
		return false
	}
	return slices.ContainsFunc(addressed([]string{asked.Text}, found.Members, false), func(seat room.Member) bool {
		return seat.ID == member.ID
	})
}
