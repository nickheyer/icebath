package policy

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// mention matches a member address: an @ and then a handle, in any case
var mention = regexp.MustCompile(`(?i)@([A-Za-z0-9][A-Za-z0-9._:-]*)`)

// everyone lists the handles that address every member at once, which no member may take
var everyone = map[string]bool{"all": true, "everyone": true}

// pass matches a reply that passes: the word pass in any case, with or without parentheses around it and a period after it, and with
// spaces around it
var pass = regexp.MustCompile(`(?i)^\(?[\s\x{0b}\x{1c}-\x{1f}\x{85}\pZ]*pass[\s\x{0b}\x{1c}-\x{1f}\x{85}\pZ]*\)?\.?$`)

// Passed reports whether a text passes: an empty text, or the word pass written the way a member writes it to say it has nothing to add
func Passed(text string) bool {
	text = strings.TrimFunc(text, blank)
	return text == "" || pass.MatchString(text)
}

// blank reports whether the rune counts as space around a text: white space, and the file, group, record and unit separators
func blank(r rune) bool {
	return unicode.IsSpace(r) || r >= 0x1c && r <= 0x1f
}

// addressed returns the members on the roster that the texts address by handle, in roster order: every member for @all or @everyone,
// and every member when the texts address nobody and all is true. A handle followed by dots, colons, underscores or dashes that make it
// match nobody, like the period at the end of a sentence, still addresses its member
func addressed(texts []string, roster []room.Member, all bool) []room.Member {
	seated := make(map[string]bool, len(roster))
	for _, member := range roster {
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

// unaddressed returns the members on the roster that a reply in the discussion addressed and that posted nothing since, in seat order.
// Every reply is read against the roster that the room seats now, regardless of the roster at the time it was written: the old handle
// for a member that left the room addresses nobody, and a member that joined later answers to its handle in a reply written before it
// joined. A member addressing itself does not count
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

// direct reports whether the user addressed the member directly in the message that the discussion answers, by handle or with @all or
// @everyone, which makes its first round reply one it may not pass on. The plan and the publication both give the roster that the room
// seats now, regardless of the roster at the time the message was written
func direct(members []room.Member, asked room.Message, member room.Member, round int) bool {
	if round != 0 {
		return false
	}
	return slices.ContainsFunc(addressed([]string{asked.Text}, members, false), func(seat room.Member) bool {
		return seat.ID == member.ID
	})
}
