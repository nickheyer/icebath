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

// Most characters of an id of the store: of a room, an event, a member, a thread, a task, a turn, a lease's process or a stop
const maxID = 128

// What an id may be: letters, digits, dots, dashes, underscores and colons, starting with a letter or a digit
var idShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]*$`)

// The text as an id of what it names, trimmed of the whitespace Python's str.strip trims, as upstream's identifier rule trims it. A
// refusal the user reads when it can't be one
func ident(text, what string) (string, error) {
	id := jsonx.PyStrip(text)
	if id == "" || utf8.RuneCountInString(id) > maxID || !idShape.MatchString(id) {
		return "", refuse(causeInvalid, "%s is not a valid %s. It has up to %d letters, digits, dots, dashes, underscores and colons, and "+
			"starts with a letter or a digit.", strconv.Quote(text), what, maxID)
	}
	return id, nil
}

// Refusal of a field of a payload or of a task that is not an id as it is kept, with nothing around it
func exact(text, what string) error {
	id, err := ident(text, what)
	if err != nil {
		return err
	}
	if id != text {
		return refuse(causeInvalid, "%s is not a valid %s: it has leading or trailing spaces.", strconv.Quote(text), what)
	}
	return nil
}

// Refusal of a profile that is not named as profiles are, which allows an underscore that an id of the rooms does not
func profiled(name string) error {
	if !config.Named(name) || len(name) > maxID {
		return refuse(causeInvalid, "%s is not the name of a profile.", strconv.Quote(name))
	}
	return nil
}

// Id of a new room that names none: room- and sixteen lower case hex digits
func NewID() string {
	return "room-" + strs.Random(8)
}

// Id of one run of icebath as the leases of rooms name it, which tells this run from the one before it on the same computer
func NewProcess() string {
	return strs.Random(16)
}

// What the run of one try at a task is started as, by which the run is found among the runs of its profile and stopped from any icebath
func Origin(identity Identity, generation int64) string {
	return identity.Room + "/" + identity.Task + "/" + strconv.FormatInt(generation, 10)
}

// Id of the event a message of the user is kept under, made from the id its sender gave it, so a message sent again is the same
// event whatever its sender calls it
func UserEventID(given string) (string, error) {
	id, err := ident(given, "message id")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(id))
	return "user:" + hex.EncodeToString(sum[:]), nil
}

// Id of the event a stop of the room's work is kept under, made from the id the stop was asked under, so a stop asked again is the same
// event
func stopEventID(cancel string) string {
	sum := sha256.Sum256([]byte(cancel))
	return "room-stop:" + hex.EncodeToString(sum[:])[:32]
}
