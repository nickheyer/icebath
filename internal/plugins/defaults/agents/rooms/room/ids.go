package room

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// maxID limits the character length of store identifiers (room, event, member, thread, task, turn, process, or stop IDs).
const maxID = 128

// idShape matches valid identifiers: ASCII letters, digits, dots, dashes, underscores, and colons, starting with a letter or digit.
var idShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// ident trims whitespace matching Python's str.strip and validates that text is a well-formed identifier.
func ident(text, what string) (string, error) {
	id := jsonx.PyStrip(text)
	if id == "" || utf8.RuneCountInString(id) > maxID || !idShape.MatchString(id) {
		return "", refuse(causeInvalid, "%s is not a valid %s. Use up to %d letters, digits, dots, dashes, underscores, or colons, starting with a letter or digit.", strconv.Quote(text), what, maxID)
	}
	return id, nil
}

// exact verifies that text is a valid identifier with no leading or trailing whitespace.
func exact(text, what string) error {
	id, err := ident(text, what)
	if err != nil {
		return err
	}
	if id != text {
		return refuse(causeInvalid, "%s is not a valid %s: leading or trailing spaces are not allowed.", strconv.Quote(text), what)
	}
	return nil
}

// profiled validates a profile name (which allows underscores and characters permitted by config.Named).
func profiled(name string) error {
	if !config.Named(name) || len(name) > maxID {
		return refuse(causeInvalid, "%s is not a valid profile name.", strconv.Quote(name))
	}
	return nil
}

// NewID generates a random room ID prefixed with "room-".
func NewID() string {
	return "room-" + strs.Random(8)
}

// NewProcess generates a random process ID for room lease ownership.
func NewProcess() string {
	return strs.Random(16)
}

// Origin returns the task-attempt identifier used to track and cancel remote runs across icebath instances.
func Origin(identity Identity, generation int64) string {
	return identity.Room + "/" + identity.Task + "/" + strconv.FormatInt(generation, 10)
}

// UserEventID derives a deterministic event ID from a client-supplied message ID for idempotent message writes.
func UserEventID(given string) (string, error) {
	id, err := ident(given, "message id")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(id))
	return "user:" + hex.EncodeToString(sum[:]), nil
}

// stopEventID derives a deterministic event ID from a stop request ID for idempotent stop writes.
func stopEventID(cancel string) string {
	sum := sha256.Sum256([]byte(cancel))
	return "room-stop:" + hex.EncodeToString(sum[:])[:32]
}
