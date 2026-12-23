package sessions

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ActivityMax is the maximum rune length for a stored activity description.
const ActivityMax = 120

// ActivityHeartbeat is the minimum interval between non-terminal activity updates in a single run.
const ActivityHeartbeat = 60 * time.Second

// activityCut is the suffix appended when BoundActivity truncates a description.
const activityCut = "..."

// Provenance constants identify the source of a session activity update.
// Unrecognized sources normalize to ProvenanceUnknown.
const (
	// ProvenanceUnknown indicates an unspecified or unrecognized activity source.
	ProvenanceUnknown = "unknown"
	// ProvenanceCompression indicates periodic progress updates during session compression.
	ProvenanceCompression = "agent.compression"
	// ProvenanceCompressionTimeout indicates compression stopped due to a timeout.
	ProvenanceCompressionTimeout = "agent.compression_timeout"
	// ProvenanceCompressionCooldown indicates compression was skipped due to a cooldown.
	ProvenanceCompressionCooldown = "agent.compression_cooldown"
	// ProvenanceCompressionTurnhold indicates a chat turn is waiting for active compression to finish.
	ProvenanceCompressionTurnhold = "agent.compression_turnhold"
)

// provenances lists all valid provenance values, starting with ProvenanceUnknown.
var provenances = [...]string{ProvenanceUnknown, ProvenanceCompression, ProvenanceCompressionTimeout, ProvenanceCompressionCooldown,
	ProvenanceCompressionTurnhold}

// Activity records transient session state during an active turn so UI surfaces can display progress before messages persist.
// Empty IDs and missing sessions are ignored without error.
type Activity interface {
	// Touch updates the session activity description, provenance, and timestamp (using current time if at is zero) when at is newer than the existing timestamp.
	// Out-of-range timestamps fail with invalid_params, and busy-store waits fail sooner than normal writes.
	Touch(ctx context.Context, id string, at time.Time, description, provenance string) error
	// ClearActivity resets the session description to empty and provenance to ProvenanceUnknown while preserving the last activity timestamp.
	// It is a no-op if already clear and uses the same short busy timeout as Touch.
	ClearActivity(ctx context.Context, id string) error
}

// BoundActivity replaces invalid UTF-8 with replacement runes, strips Python-style boundary whitespace, and truncates descriptions exceeding ActivityMax runes with "...".
func BoundActivity(description string) string {
	text := jsonx.PyStrip(strings.ToValidUTF8(description, string(utf8.RuneError)))
	if utf8.RuneCountInString(text) <= ActivityMax {
		return text
	}
	return strs.Head(text, ActivityMax-utf8.RuneCountInString(activityCut)) + activityCut
}

// NormalizeProvenance trims Python-style whitespace and returns the matching Provenance constant (case-sensitive), or ProvenanceUnknown.
func NormalizeProvenance(provenance string) string {
	if trimmed := jsonx.PyStrip(provenance); slices.Contains(provenances[:], trimmed) {
		return trimmed
	}
	return ProvenanceUnknown
}

// TerminalCompression reports whether provenance represents a terminal compression state (timeout, cooldown, or turn-hold wait) that bypasses throttling.
func TerminalCompression(provenance string) bool {
	switch NormalizeProvenance(provenance) {
	case ProvenanceCompressionTimeout, ProvenanceCompressionCooldown, ProvenanceCompressionTurnhold:
		return true
	}
	return false
}
