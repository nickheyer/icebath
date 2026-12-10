package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"google.golang.org/protobuf/proto"
)

// The chat key of the donor of orphanIncident, and the identity the orphan live reads once it took that key
const (
	incidentKey     = "agent:main:chatapp:dm:7"
	incidentAdopted = incidentKey + `|7|dm||u7|{"platform":"chatapp","chat_id":"7"}|Donor|stale||open`
)

// repairLine is one line the orphan repair told, with its tone
type repairLine struct {
	text string
	tone sessions.Tone
}

// maintainedOrphans runs the orphan repair task of the store with the request and returns every line it told and what it answered. each,
// when it is set, runs on every line as the repair tells it, before the repair goes on
func maintainedOrphans(t *testing.T, st *store, request *sessionsv1.MaintainRequest, each func(line string)) ([]repairLine, error) {
	t.Helper()
	request.Task = sessionsv1.Task_TASK_ORPHANS
	var lines []repairLine
	err := st.Maintain(t.Context(), request, func(line string, tone sessions.Tone) {
		lines = append(lines, repairLine{text: line, tone: tone})
		if each != nil {
			each(line)
		}
	})
	return lines, err
}

// repairTold fails the test unless the repair told exactly the lines, in order and each in its tone
func repairTold(t *testing.T, got []repairLine, want ...repairLine) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("the repair told %+v, want %+v", got, want)
	}
}

// repairUnneeded fails the test unless the repair answered a *sessions.Unneeded with the text
func repairUnneeded(t *testing.T, err error, text string) {
	t.Helper()
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); !ok || unneeded.Text != text {
		t.Fatalf("the repair answered %v, want that it had nothing to do: %s", err, text)
	}
}

// columnsOf reads orphanColumns of each session, by id
func columnsOf(t *testing.T, st *store, ids ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, id := range ids {
		out[id] = orphanColumns(t, st, id)
	}
	return out
}

// columnsKept fails the test unless every session reads the columns it read before
func columnsKept(t *testing.T, st *store, before map[string]string) {
	t.Helper()
	for id, columns := range before {
		if got := orphanColumns(t, st, id); got != columns {
			t.Fatalf("%s changed from %q to %q", id, columns, got)
		}
	}
}

// incidentRepaired fails the test unless the orphan live holds the chat identity of stale and stale ended for the repair
func incidentRepaired(t *testing.T, st *store) {
	t.Helper()
	if got := orphanColumns(t, st, "live"); got != incidentAdopted {
		t.Fatalf("the repaired orphan reads %q, want %q", got, incidentAdopted)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndSupersededByRepair+"|ended") {
		t.Fatalf("the donor reads %q, want it ended for the repair", got)
	}
}

// liveTakes is the line that tells the orphan live of orphanIncident takes the chat key of stale, found by the window
var liveTakes = repairLine{text: "live (chatapp, 6 messages) takes the chat key " + incidentKey + " of stale, found by " + sessions.EvidenceContiguity +
	".", tone: sessions.ToneSaid}

// liveRepaired is the pair of lines that close a repair of the orphan live of orphanIncident alone
var liveRepaired = []repairLine{{text: "live now has the chat key " + incidentKey + ".", tone: sessions.ToneGood},
	{text: "Repaired 1 of 1 session.", tone: sessions.ToneGood}}

// liveAlone is the line that tells the orphan live of orphanIncident has no donor within the window of the seconds given
func liveAlone(seconds string) repairLine {
	return repairLine{text: "live (chatapp, 6 messages) can't be repaired: no keyed session of this chat app fell quiet within " + seconds +
		" of this session's start.", tone: sessions.ToneWarn}
}

// The repair tells every orphan of the profile, oldest started first, with the donor whose chat key it takes or why it can't be repaired.
// A dry run ends there with how many can be repaired and writes nothing. Without it, each adoptable orphan takes its donor's chat identity
// and the donor ends for the repair, while an orphan without a donor stays as it was. On the next run the repaired session is no orphan,
// and an orphan that can't be repaired alone leaves the repair nothing to do
func TestOrphanRepairListsOnADryRunAndRepairsWithout(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	orphanRow(t, st, "far", map[string]any{"user_id": "u9", "started_at": 20000.0, "last_activity_at": 21000.0})
	for range 2 {
		orphanMessage(t, st, "far", 21000)
	}
	far := repairLine{text: "far (chatapp, 2 messages) can't be repaired: no keyed session of this chat app fell quiet within 900s of this " +
		"session's start.", tone: sessions.ToneWarn}
	before := columnsOf(t, st, "live", "stale", "far")
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", DryRun: true}, nil)
	if err != nil {
		t.Fatalf("the dry run failed: %v", err)
	}
	repairTold(t, lines, liveTakes, far, repairLine{text: "1 of 2 sessions can be repaired. Run the repair without a dry run to repair them.",
		tone: sessions.ToneGood})
	columnsKept(t, st, before)

	lines, err = maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, nil)
	if err != nil {
		t.Fatalf("the repair failed: %v", err)
	}
	repairTold(t, lines, append([]repairLine{liveTakes, far}, liveRepaired...)...)
	incidentRepaired(t, st)
	columnsKept(t, st, map[string]string{"far": before["far"]})

	lines, err = maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, nil)
	repairUnneeded(t, err, "1 session lost the chat identity, and none can be repaired for sure.")
	repairTold(t, lines, far)
}

// The window is the one the request sets, and a request without a window reads the default of 900 seconds, and a window of 0 or less is used as it is. A
// donor that fell quiet 1000 seconds before the orphan started is none within the default window or a narrower one, which the repair
// tells in the seconds of that window and changes nothing for, and the donor of a window of 1200 seconds the orphan takes the key of
func TestOrphanRepairTakesTheWindowOfTheRequest(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET started_at = 6000 WHERE id = 'live'`)
	before := columnsOf(t, st, "live", "stale")
	for gap, seconds := range map[int32]string{0: "0s", -5: "-5s", 30: "30s"} {
		lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", GapSeconds: proto.Int32(gap)}, nil)
		repairUnneeded(t, err, "1 session lost the chat identity, and none can be repaired for sure.")
		repairTold(t, lines, liveAlone(seconds))
		columnsKept(t, st, before)
	}
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, nil)
	repairUnneeded(t, err, "1 session lost the chat identity, and none can be repaired for sure.")
	repairTold(t, lines, liveAlone("900s"))
	columnsKept(t, st, before)
	lines, err = maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", GapSeconds: proto.Int32(1200)}, nil)
	if err != nil {
		t.Fatalf("the repair with a window of 1200 seconds failed: %v", err)
	}
	repairTold(t, lines, append([]repairLine{liveTakes}, liveRepaired...)...)
	incidentRepaired(t, st)
}

// A keyed session of another profile is never the donor, whether the request names the orphan's profile or every profile, and a profile
// whose sessions all keep their chat identity leaves the repair nothing to do. Neither run changes a session
func TestOrphanRepairKeepsToTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET profile = 'work' WHERE id = 'stale'`)
	before := columnsOf(t, st, "live", "stale")
	for _, profile := range []string{"default", ""} {
		lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: profile}, nil)
		repairUnneeded(t, err, "1 session lost the chat identity, and none can be repaired for sure.")
		repairTold(t, lines, liveAlone("900s"))
	}
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "work"}, nil)
	repairUnneeded(t, err, "No chat app session is missing its chat identity.")
	repairTold(t, lines)
	columnsKept(t, st, before)
}

// An orphan that changed between the check and its repair is told as not repaired, in the tone of a warning that the count of the repaired
// takes too, and the orphan and its donor keep what they had
func TestOrphanRepairTellsOfAnOrphanThatChanged(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	keyed := func(line string) {
		if strings.Contains(line, " takes the chat key ") {
			fencedExec(t, st, `UPDATE sessions SET session_key = 'agent:main:chatapp:dm:8' WHERE id = 'live'`)
		}
	}
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, keyed)
	if err != nil {
		t.Fatalf("the repair failed: %v", err)
	}
	repairTold(t, lines, liveTakes, repairLine{text: "live was not repaired, because it or stale changed since the check.", tone: sessions.ToneWarn},
		repairLine{text: "Repaired 0 of 1 session.", tone: sessions.ToneWarn})
	if got := orphanColumns(t, st, "live"); got != "agent:main:chatapp:dm:8||||u7|||||open" {
		t.Fatalf("the orphan that changed reads %q", got)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndIdle+"|ended") {
		t.Fatalf("the donor of an orphan that changed reads %q, want it as it ended", got)
	}
}

// A store with no orphan leaves the repair nothing to do, on a dry run too, and tells no line: a keyed session with messages and an
// unkeyed one without messages are no orphans
func TestOrphanRepairWithoutOrphansHasNothingToDo(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, dry := range []bool{false, true} {
		lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", DryRun: dry}, nil)
		repairUnneeded(t, err, "No chat app session is missing its chat identity.")
		repairTold(t, lines)
	}
	orphanRow(t, st, "keyed", map[string]any{"session_key": "agent:main:chatapp:dm:1"})
	orphanMessage(t, st, "keyed", 200)
	orphanRow(t, st, "silent", nil)
	before := columnsOf(t, st, "keyed", "silent")
	for _, dry := range []bool{false, true} {
		lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", DryRun: dry}, nil)
		repairUnneeded(t, err, "No chat app session is missing its chat identity.")
		repairTold(t, lines)
	}
	columnsKept(t, st, before)
}
