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

// What starts the id of a task, before the 48 hex digits the events of its reply are named by
const taskPrefix = "dtask:"

var (
	// What the id of a task is
	taskShape = regexp.MustCompile(`^dtask:[0-9a-f]{48}$`)
	// What the id of the event of a message of the user is, as room.UserEventID makes it
	messageShape = regexp.MustCompile(`^user:[0-9a-f]{64}$`)
	// What a turn id is: the seq of the message the discussion answers, the round, the place in it, the seq the member had read through
	// once it answered, and the digest of the member
	turnShape = regexp.MustCompile(`^d([1-9][0-9]*)\.r(0|[1-9][0-9]*)\.p([0-5])\.s([1-9][0-9]*)\.m([0-9a-f]{24})$`)
)

// Where a turn id says its reply stands
type turn struct {
	source, seen int64
	round, index int
	member       string
}

// What the turn id says, false for one that is no turn of a discussion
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

// memberDigest returns a member's digest for its reply turn ids. It hashes the member's id and handle, never its profile, so renaming a
// profile does not change any turn id
func memberDigest(member room.Member) string {
	sum := sha256.Sum256([]byte(member.ID + "\x00" + member.Handle))
	return hex.EncodeToString(sum[:])[:24]
}

// Id of the turn of a reply: d<seq of the discussion>.r<round>.p<place>.s<seen>.m<digest of the member>
func turnID(source int64, round, index int, seen int64, member room.Member) string {
	return fmt.Sprintf("d%d.r%d.p%d.s%d.m%s", source, round, index, seen, memberDigest(member))
}

// What the id of a task is made from: the reply it is, and all its member is sent for it
type seed struct {
	Room   string    `json:"room"`
	Thread string    `json:"thread"`
	Turn   string    `json:"turn"`
	Work   room.Work `json:"work"`
}

// Id of the task of a reply: dtask: and the first 48 hex digits of the SHA-256 of what it is made from, so the same reply planned again
// is the same task
func taskID(identity room.Identity, work room.Work) (string, error) {
	// A routing task's id leaves its prompt out: the plan makes the task again on every read to find how it ended, and the prompt names the
	// room and its members, which a rename changes after the task ran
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

// The 48 hex digits of a task the events of its reply are named by
func taskDigest(task string) string {
	return strings.TrimPrefix(task, taskPrefix)
}

// Id of the event the reply of the task is written under (dmessage:<digest>), which its files are committed to before it is written
func ReplyID(task room.Task) string {
	return "dmessage:" + taskDigest(task.Task)
}

// Id of the event that tells how the reply of the task ended: dterminal:<digest>
func terminalID(task string) string {
	return "dterminal:" + taskDigest(task)
}

// Id of the event that tells the try of the task was put off: ddeferred:<digest>:g<generation>
func deferredID(task string, generation int64) string {
	return "ddeferred:" + taskDigest(task) + ":g" + strconv.FormatInt(generation, 10)
}

// Id of the event that tells the try of the task started: dstarted:<digest>:g<generation>
func startedID(task string, generation int64) string {
	return "dstarted:" + taskDigest(task) + ":g" + strconv.FormatInt(generation, 10)
}

// Id of the event that tells the discussion came to rest for the reason, with the Continues it took when it took any:
// dactivity:<discussion>:<reason>[:c<continues>]
func activityID(discussion, reason string, continues int) string {
	if continues > 0 {
		return "dactivity:" + discussion + ":" + reason + ":c" + strconv.Itoa(continues)
	}
	return "dactivity:" + discussion + ":" + reason
}

// Id of the event that lets the discussion go on for the grant-th time: dcontinue:<discussion>:<grant>
func continueID(discussion string, grant int) string {
	return "dcontinue:" + discussion + ":" + strconv.Itoa(grant)
}

// Id of the notice that the members could not be given their replies, once for the newest event of the log: prepare-stalled:<latest>
func stallID(latest int64) string {
	return "prepare-stalled:" + strconv.FormatInt(latest, 10)
}
