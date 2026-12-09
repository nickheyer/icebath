package sessions

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// ActivityMax is the most characters that a stored activity description keeps. BoundActivity cuts a longer description to fit
const ActivityMax = 120

// ActivityHeartbeat is the least time between two activity stamps of one run that are not terminal
const ActivityHeartbeat = 60 * time.Second

// activityCut ends a description that BoundActivity cut, within the ActivityMax characters
const activityCut = "..."

// The Provenance constants name the source that stamped the activity of a session. The store keeps one of them with every stamp, and it
// keeps ProvenanceUnknown for a stamp from any other source.
const (
	// A stamp from a source without a name of its own
	ProvenanceUnknown = "unknown"
	// The heartbeat while compression summarizes the session
	ProvenanceCompression = "agent.compression"
	// Compression gave up after it made no progress for too long
	ProvenanceCompressionTimeout = "agent.compression_timeout"
	// Compression was blocked, such as by the cooldown after a failed summary
	ProvenanceCompressionCooldown = "agent.compression_cooldown"
	// A chat app turn waited on a compression that held the session
	ProvenanceCompressionTurnhold = "agent.compression_turnhold"
)

// provenances lists every provenance the store keeps, ProvenanceUnknown first
var provenances = [...]string{ProvenanceUnknown, ProvenanceCompression, ProvenanceCompressionTimeout, ProvenanceCompressionCooldown,
	ProvenanceCompressionTurnhold}

// Activity stamps what a session is doing while a turn runs, so the windows and chat apps that show the session see it before any message
// lands. A stamp only observes the session: an empty id does nothing, and a session that does not exist takes no stamp and gives no
// error.
type Activity interface {
	// Touch stamps the activity of the session at the time at, or at the current time when at is zero. It stores the description as
	// BoundActivity gives it and the provenance as NormalizeProvenance gives it, the three together, and only when at is later than the
	// last activity of the session, so a stamp never moves the activity time back. A time outside the window that Trusted accepts is
	// refused with the reason invalid_params. A busy store makes the stamp give up sooner than other writes, because a stamp must not hold
	// up the turn that makes it.
	Touch(ctx context.Context, id string, at time.Time, description, provenance string) error
	// ClearActivity empties the activity description of the session and sets its provenance to ProvenanceUnknown, for when a turn ends. It
	// keeps the last activity time, so the idle clocks that read the time stay continuous, and it writes nothing when the activity is clear
	// already. A busy store makes it give up as soon as Touch does.
	ClearActivity(ctx context.Context, id string) error
}

// BoundActivity returns the description that the store keeps for an activity. Bytes that are not UTF-8 become the replacement character,
// the white space that Python's str.strip() cuts goes from both ends, and a text longer than ActivityMax characters keeps its first
// characters followed by three periods, all within ActivityMax characters.
func BoundActivity(description string) string {
	text := jsonx.PyStrip(strings.ToValidUTF8(description, string(utf8.RuneError)))
	if utf8.RuneCountInString(text) <= ActivityMax {
		return text
	}
	return strs.Head(text, ActivityMax-utf8.RuneCountInString(activityCut)) + activityCut
}

// NormalizeProvenance returns the provenance that the store keeps for a source. That is the source itself when, without the white space
// that Python's str.strip() cuts from its ends, it equals one of the Provenance constants exactly, case included, and ProvenanceUnknown
// for anything else.
func NormalizeProvenance(provenance string) string {
	if trimmed := jsonx.PyStrip(provenance); slices.Contains(provenances[:], trimmed) {
		return trimmed
	}
	return ProvenanceUnknown
}

// TerminalCompression reports whether a stamp with the provenance ends the time when a session shows as compressing: a timeout, a block
// or a turn hold. A writer that limits how often it stamps lets such a stamp through at once, so a session never keeps showing a
// compression that stopped.
func TerminalCompression(provenance string) bool {
	switch NormalizeProvenance(provenance) {
	case ProvenanceCompressionTimeout, ProvenanceCompressionCooldown, ProvenanceCompressionTurnhold:
		return true
	}
	return false
}
