package sessions

import (
	"encoding/hex"
	"regexp"
	"time"

	"github.com/google/uuid"
)

// Widths in hex digits for the random tail on a minted session id
const (
	// DefaultHex is the width for a session started anywhere except a chat app and an import: the terminal app, the API, an editor, a
	// scheduled run, a subagent, a branch and a continuation
	DefaultHex = 6
	// GatewayHex is the width for a session started in a chat app
	GatewayHex = 8
	// ImportHex is the width for an imported session that needs a new id: a session restored from an export, adopted from another tool
	// or brought in by a migration, because one import mints many ids within a second
	ImportHex = 12
)

// IDPattern matches the date and time stamp at the start of a minted session id: eight digits, an underscore, six digits and an
// underscore. It checks only that prefix, so any random tail after it matches. A digit is any Unicode decimal digit
var IDPattern = regexp.MustCompile(`^\p{Nd}{8}_\p{Nd}{6}_`)

// shapes lists every session id shape that a store keeps: the stamp NewID mints, and the ids Hermes surfaces derive for scheduled runs,
// background tasks, hosted rooms, the API server and editors, which an import or a restore keeps unchanged. A digit is any Unicode
// decimal digit, and an id matches with one line feed after its shape too
var shapes = []*regexp.Regexp{
	IDPattern,
	// A scheduled run: cron_, the job id, the date and the time. A job id starts with a letter or a digit
	regexp.MustCompile(`^cron_[A-Za-z0-9][A-Za-z0-9._-]*_\p{Nd}{8}_\p{Nd}{6}\n?\z`),
	// A /bg background task: bg_, then the time of day and an underscore when the command line or a chat app started the task, then six hex
	// digits
	regexp.MustCompile(`^bg_(?:\p{Nd}{6}_)?[0-9a-f]{6}\n?\z`),
	// A hosted room: room_ and 32 hex digits from a hash
	regexp.MustCompile(`^room_[0-9a-f]{32}\n?\z`),
	// A session made through the API server: api_, the Unix time in seconds and eight hex digits
	regexp.MustCompile(`^api_\p{Nd}{9,}_[0-9a-f]{8}\n?\z`),
	// A chat completions session the API server derives: api- and 16 hex digits from a hash
	regexp.MustCompile(`^api-[0-9a-f]{16}\n?\z`),
	// A run started through the API server with no session given: run_ and 32 hex digits
	regexp.MustCompile(`^run_[0-9a-f]{32}\n?\z`),
	// An editor session or a responses request: a random version 4 UUID in lowercase
	regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\n?\z`),
}

// KnownID reports whether value has a session id shape that Hermes or icebath mints. Lost-and-found salvage reads a cell with such a
// shape as a session id and every other cell as something else
func KnownID(value string) bool {
	for _, shape := range shapes {
		if shape.MatchString(value) {
			return true
		}
	}
	return false
}

// NewID mints a session id: the local date and time in at to the second, an underscore, and the first width hex digits from a random
// version 4 UUID in lowercase. A zero at means the current time. A width of 32 or more gives all 32 digits, and a negative width drops
// that many digits from the end, so -4 gives 28 digits and -32 or less gives an empty tail. A local time before year 0 mints the stamp
// 00000101_000000 and a local time after year 9999 mints 99991231_235959, so the date keeps eight digits and every minted id passes
// KnownID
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
