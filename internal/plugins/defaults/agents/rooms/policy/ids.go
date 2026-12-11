package policy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/rooms/room"
)

// taskPrefix precedes the 48-character hex digest in task IDs.
const taskPrefix = "dtask:"

var (
	// taskShape matches a room task ID.
	taskShape = regexp.MustCompile(`^dtask:[0-9a-f]{48}$`)
	// messageShape matches a user message event ID created by room.UserEventID.
	messageShape = regexp.MustCompile(`^user:[0-9a-f]{64}$`)
	// turnShape parses a turn ID encoding source sequence, round, index, seen sequence, and member digest.
	turnShape = regexp.MustCompile(`^d([1-9][0-9]*)\.r(0|[1-9][0-9]*)\.p([0-5])\.s([1-9][0-9]*)\.m([0-9a-f]{24})$`)
)

// turn stores the parsed components of a turn ID.
type turn struct {
	source, seen int64
	round, index int
	member       string
}

// parseTurn parses a turn ID and returns false if it does not match turnShape.
func parseTurn(id string) (turn, bool) {
	match := turnShape.FindStringSubmatch(id)
	if match == nil {
		return turn{}, false
	}
	source, badSource := strconv.ParseInt(match[1], 10, 64)
	round, badRound := strconv.Atoi(match[2])
	index, badIndex := strconv.Atoi(match[3])
	seen, badSeen := strconv.ParseInt(match[4], 10, 64)
	if errors.Join(badSource, badRound, badIndex, badSeen) != nil {
		return turn{}, false
	}
	return turn{source: source, seen: seen, round: round, index: index, member: match[5]}, true
}

// memberDigest returns a 24-hex-character digest of member ID and handle, excluding profile so renames do not alter turn IDs.
func memberDigest(member room.Member) string {
	sum := sha256.Sum256([]byte(member.ID + "\x00" + member.Handle))
	return hex.EncodeToString(sum[:])[:24]
}

// turnID formats a turn ID: d<source>.r<round>.p<index>.s<seen>.m<memberDigest>.
func turnID(source int64, round, index int, seen int64, member room.Member) string {
	return fmt.Sprintf("d%d.r%d.p%d.s%d.m%s", source, round, index, seen, memberDigest(member))
}

// seed stores the fields hashed to produce a deterministic task ID.
type seed struct {
	Room   string    `json:"room"`
	Thread string    `json:"thread"`
	Turn   string    `json:"turn"`
	Work   room.Work `json:"work"`
}

// taskID computes a deterministic task ID (dtask:<48-hex>) for the planned reply.
func taskID(identity room.Identity, work room.Work) (string, error) {
	// Omit Prompt for routing tasks because re-planning after a room or member rename changes the prompt text.
	if work.Routing {
		work.Prompt = ""
	}
	encoded, err := json.Marshal(seed{Room: identity.Room, Thread: identity.Thread, Turn: identity.Turn, Work: work})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return taskPrefix + hex.EncodeToString(sum[:])[:48], nil
}

// taskDigest returns the 48-hex-character digest portion of a task ID.
func taskDigest(task string) string {
	return strings.TrimPrefix(task, taskPrefix)
}

// ReplyID returns the reply event ID (dmessage:<digest>) used for committing attachments and posting replies.
func ReplyID(task room.Task) string {
	return "dmessage:" + taskDigest(task.Task)
}

// terminalID returns the terminal outcome event ID (dterminal:<digest>).
func terminalID(task string) string {
	return "dterminal:" + taskDigest(task)
}

// toolsID returns the tool record event ID (dtools:<digest>).
func toolsID(task string) string {
	return "dtools:" + taskDigest(task)
}

// deferredID returns the deferral event ID (ddeferred:<digest>:g<generation>).
func deferredID(task string, generation int64) string {
	return "ddeferred:" + taskDigest(task) + ":g" + strconv.FormatInt(generation, 10)
}

// startedID returns the start event ID (dstarted:<digest>:g<generation>).
func startedID(task string, generation int64) string {
	return "dstarted:" + taskDigest(task) + ":g" + strconv.FormatInt(generation, 10)
}

// activityID returns the discussion activity event ID (dactivity:<discussion>:<reason>[:c<continues>]).
func activityID(discussion, reason string, continues int) string {
	if continues > 0 {
		return "dactivity:" + discussion + ":" + reason + ":c" + strconv.Itoa(continues)
	}
	return "dactivity:" + discussion + ":" + reason
}

// continueID returns the continuation event ID (dcontinue:<discussion>:<grant>).
func continueID(discussion string, grant int) string {
	return "dcontinue:" + discussion + ":" + strconv.Itoa(grant)
}

// stallID returns the outage event ID (prepare-stalled:<latest>).
func stallID(latest int64) string {
	return "prepare-stalled:" + strconv.FormatInt(latest, 10)
}
