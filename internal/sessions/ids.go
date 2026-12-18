package sessions

import (
	"encoding/hex"
	"regexp"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Random hex suffix lengths for minted session IDs.
const (
	// DefaultHex is the suffix width for terminal, API, editor, scheduled, subagent, branch, and continuation sessions.
	DefaultHex = 6
	// GatewayHex is the suffix width for chat gateway sessions.
	GatewayHex = 8
	// ImportHex is the suffix width for imported sessions to avoid collisions within the same second.
	ImportHex = 12
)

// IDPattern returns the pattern matching the leading YYYYMMDD_HHMMSS_ timestamp prefix of a minted session ID (supporting Unicode
// decimal digits).
var IDPattern = lazyRegexp(`^\p{Nd}{8}_\p{Nd}{6}_`)

// shapes returns all recognized session ID patterns (with optional trailing newline) preserved during import and recovery.
var shapes = sync.OnceValue(func() []*regexp.Regexp {
	return []*regexp.Regexp{
		IDPattern(),
		// Scheduled run: cron_<job_id>_YYYYMMDD_HHMMSS
		regexp.MustCompile(`^cron_[A-Za-z0-9][A-Za-z0-9._-]*_\p{Nd}{8}_\p{Nd}{6}\n?\z`),
		// Background task: bg_[HHMMSS_]<6 hex>
		regexp.MustCompile(`^bg_(?:\p{Nd}{6}_)?[0-9a-f]{6}\n?\z`),
		// Hosted room: room_<32 hex>
		regexp.MustCompile(`^room_[0-9a-f]{32}\n?\z`),
		// API server session: api_<unix_sec>_<8 hex>
		regexp.MustCompile(`^api_\p{Nd}{9,}_[0-9a-f]{8}\n?\z`),
		// Derived chat completions session: api-<16 hex>
		regexp.MustCompile(`^api-[0-9a-f]{16}\n?\z`),
		// Ad-hoc API run: run_<32 hex>
		regexp.MustCompile(`^run_[0-9a-f]{32}\n?\z`),
		// Editor or responses session: lowercase UUIDv4
		regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\n?\z`),
	}
})

// lazyRegexp returns an accessor that compiles expr on first use and returns the same regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// KnownID reports whether value matches any recognized session ID format for salvage recovery.
func KnownID(value string) bool {
	for _, shape := range shapes() {
		if shape.MatchString(value) {
			return true
		}
	}
	return false
}

// NewID generates a session ID from the local timestamp of at (clamped to years 0..9999) and width hex characters from a UUIDv4 (negative width trims from 32).
func NewID(at time.Time, width int) string {
	if at.IsZero() {
		at = time.Now()
	}
	at = at.Local()
	switch year := at.Year(); {
	case year < 0:
		at = time.Date(0, time.January, 1, 0, 0, 0, 0, time.Local)
	case year > 9999:
		at = time.Date(9999, time.December, 31, 23, 59, 59, 0, time.Local)
	}
	switch {
	case width < 0:
		width = max(0, 32+width)
	case width > 32:
		width = 32
	}
	random := uuid.New()
	return at.Format("20060102_150405") + "_" + hex.EncodeToString(random[:])[:width]
}
