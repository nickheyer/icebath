package policy

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"sync"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// Discussion limits and identifier constraints.
const (
	// Minimum and maximum members allowed in a room.
	MinMembers = 2
	MaxMembers = 6
	// MaxTextBytes caps message and reply text so events stay within the room log event limit.
	MaxTextBytes = 64 << 10
	// Thread is the default thread name when none is specified.
	Thread = "main"
	// Maximum thread messages included in a reply prompt.
	deltaLines = 24
	// MaxID is the length limit in bytes for member handles, member IDs and thread names.
	MaxID = 128
	// IDPattern is the shape of member handles, member IDs and thread names.
	IDPattern = `^[A-Za-z0-9][A-Za-z0-9._:-]*$`
)

// Decision kinds returned by Plan.
const (
	// Idle indicates no action is needed (all discussions settled, room disbanded, or snapshot lags behind the log).
	Idle = "idle"
	// Admit indicates Identity and Work describe the next queued reply.
	Admit = "admit"
	// Rest indicates Draft contains a fenced room.Activity event settling the discussion.
	Rest = "rest"
)

// Suffix appended when a reply exceeds MaxTextBytes.
const truncated = "\n\n[Reply truncated. Ask the member to share the full result as a file.]"

// compiled returns an accessor that compiles expr on first use and returns the same regexp on every call.
func compiled(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Pattern for valid store identifiers.
var idShape = compiled(IDPattern)

// Limits configures the maximum rounds and replies per user message before pausing.
type Limits struct{ Rounds, Messages int }

// Capacity returns the maximum number of log events a single discussion can occupy for Store.Widen.
func (l Limits) Capacity() int64 {
	rounds, messages := int64(max(l.Rounds, 0)), int64(max(l.Messages, 0))
	if rounds > math.MaxInt32 || messages > math.MaxInt32 {
		return math.MaxInt64
	}
	// Each continuation multiplies the discussion round and message budgets.
	budgets := int64(room.MaxContinues) + 1
	// Worst-case turns: one per round per member plus one per attachment message within the prompt window.
	turns := MaxMembers * (budgets*rounds + 1 + budgets*messages + deltaLines)
	// Include opening message, routing events, continuations, and reply start/outcome events.
	return 3 + room.MaxContinues + 2*turns
}

// Decision represents the next action for a room: Idle, Admit, Rest, or Route.
type Decision struct {
	Kind string
	// Queued reply details for Admit.
	Identity room.Identity
	Work     room.Work
	// Activity or routing draft for Rest or Route.
	Draft room.Draft
}

// shaped reports whether text is a valid store identifier within MaxID bytes.
func shaped(text string) bool {
	return len(text) <= MaxID && idShape().MatchString(text)
}

// refused formats a room.Refusal error.
func refused(format string, args ...any) error {
	return &room.Refusal{Message: fmt.Sprintf(format, args...)}
}

// broken formats a room log integrity error.
func broken(format string, args ...any) error {
	return fmt.Errorf(format, args...)
}

// cut truncates text to at most limit valid UTF-8 bytes and appends note, or returns trimmed note if nothing fits.
func cut(text string, limit int, note string) string {
	if len(text) <= limit {
		return text
	}
	if kept := strings.ToValidUTF8(text[:max(0, limit-len(note))], ""); kept != "" {
		return kept + note
	}
	return strings.TrimSpace(note)
}
