package policy

import (
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// What a discussion takes and holds
const (
	// Fewest and most members a room seats for its discussions
	MinMembers = 2
	MaxMembers = 6
	// MaxTextBytes is the byte limit for a user's message text and a reply's text, which keeps every event within the room log's event limit
	// that each icebath keeping the room enforces
	MaxTextBytes = 64 << 10
	// Thread of a message that names none
	Thread = "main"
	// Messages of the thread a prompt repeats at most
	deltaLines = 24
	// Most characters of an id the store keeps, such as a thread or a handle
	maxID = 128
)

// What comes next for a room
const (
	// Nothing to write: every discussion rests, the room was disbanded, or the log as the room was read holds events past those the index
	// handed over, so the next reply is in the log's future and the next look reads it
	Idle = "idle"
	// Identity and Work are the next reply owed
	Admit = "admit"
	// Draft is the room.activity that says the discussion came to rest, fenced on the seq the index read through
	Rest = "rest"
)

// What a reply cut to the text a room keeps ends with
const truncated = "\n\n[Reply truncated. Ask the member to share the full result as a file.]"

// What an id the store keeps may be: letters, digits, dots, dashes, underscores and colons, starting with a letter or a digit
var idShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// How long a discussion goes before it pauses, as the settings have it: the most rounds and the most replies after one message
type Limits struct{ Rounds, Messages int }

// Events of one discussion the index must hold for the limits with every Continue used: what Store.Widen is given
func (l Limits) Capacity() int64 {
	rounds, messages := int64(max(l.Rounds, 0)), int64(max(l.Messages, 0))
	if rounds > math.MaxInt32 || messages > math.MaxInt32 {
		return math.MaxInt64
	}
	// Each Continue gives the discussion its rounds and its replies once more
	budgets := int64(room.MaxContinues) + 1
	// A member answers once a round, and once more in a round for each message with files it was not handed yet: the message of the
	// person, the replies, and the messages of the thread before it that a prompt repeats
	turns := MaxMembers * (budgets*rounds + 1 + budgets*messages + deltaLines)
	// The message, the pick of who takes it with the end of the routing task of a lead, each Continue, and for every reply what it posted
	// and how it ended
	return 3 + room.MaxContinues + 2*turns
}

// What comes next for a room, one of Idle, Admit, Rest and Route, with what that kind needs
type Decision struct {
	Kind string
	// Reply owed next, for Admit
	Identity room.Identity
	Work     room.Work
	// Event that says the discussion came to rest, for Rest, and the room.routed event of the router's pick, for Route
	Draft room.Draft
}

// Whether the text is an id as the store keeps it
func shaped(text string) bool {
	return len(text) <= maxID && idShape.MatchString(text)
}

// A refusal in the words given, which errors.Is matches as room.ErrInvalid
func refused(format string, args ...any) error {
	return &room.Refusal{Message: fmt.Sprintf(format, args...)}
}

// A log no decision can be made from, in words a user reads
func broken(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

// Text in at most limit bytes: cut at a whole character with the note after it when it was longer, the note alone when nothing of the
// text fits before it
func cut(text string, limit int, note string) string {
	if len(text) <= limit {
		return text
	}
	if kept := strings.ToValidUTF8(text[:max(0, limit-len(note))], ""); kept != "" {
		return kept + note
	}
	return strings.TrimSpace(note)
}
