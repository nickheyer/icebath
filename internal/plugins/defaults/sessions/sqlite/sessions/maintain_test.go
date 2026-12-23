package sessions

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"google.golang.org/protobuf/proto"
)

// Chat key for the donor in orphanIncident and expected identity columns for live after adoption.
const (
	incidentKey     = "agent:main:chatapp:dm:7"
	incidentAdopted = incidentKey + `|7|dm||u7|{"platform":"chatapp","chat_id":"7"}|Donor|stale||open`
)

// repairLine records one progress line emitted by orphan repair along with its tone.
type repairLine struct {
	text string
	tone sessions.Tone
}

// maintainedOrphans runs TASK_ORPHANS and returns all progress lines and the final error.
// If non-nil, each runs synchronously as each progress line is emitted.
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

// repairTold fails unless got matches want in order, text, and tone.
func repairTold(t *testing.T, got []repairLine, want ...repairLine) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected repair output %+v, want %+v", got, want)
	}
}

// repairUnneeded fails unless err is *sessions.Unneeded with the expected text.
func repairUnneeded(t *testing.T, err error, text string) {
	t.Helper()
	if unneeded, ok := errors.AsType[*sessions.Unneeded](err); !ok || unneeded.Text != text {
		t.Fatalf("unexpected repair error %v, want Unneeded(%q)", err, text)
	}
}

// columnsOf returns orphanColumns for each session ID.
func columnsOf(t *testing.T, st *store, ids ...string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, id := range ids {
		out[id] = orphanColumns(t, st, id)
	}
	return out
}

// columnsKept fails if any session's columns changed from before.
func columnsKept(t *testing.T, st *store, before map[string]string) {
	t.Helper()
	for id, columns := range before {
		if got := orphanColumns(t, st, id); got != columns {
			t.Fatalf("%s changed from %q to %q", id, columns, got)
		}
	}
}

// incidentRepaired verifies live adopted stale's chat identity and stale ended as superseded.
func incidentRepaired(t *testing.T, st *store) {
	t.Helper()
	if got := orphanColumns(t, st, "live"); got != incidentAdopted {
		t.Fatalf("repaired orphan columns = %q, want %q", got, incidentAdopted)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndSupersededByRepair+"|ended") {
		t.Fatalf("donor columns = %q, want %s|ended suffix", got, sessions.EndSupersededByRepair)
	}
}

// liveTakes is the expected progress line when live adopts stale's chat key.
var liveTakes = repairLine{text: "live (chatapp, 6 messages) adopts chat key " + incidentKey + " from stale (matched by " + sessions.EvidenceContiguity +
	").", tone: sessions.ToneSaid}

// liveRepaired contains the completion lines when repairing only live.
var liveRepaired = []repairLine{{text: "live now has chat key " + incidentKey + ".", tone: sessions.ToneGood},
	{text: "Repaired 1 of 1 session.", tone: sessions.ToneGood}}

// liveAlone returns the expected warning line when live has no matching donor within seconds.
func liveAlone(seconds string) repairLine {
	return repairLine{text: "live (chatapp, 6 messages) cannot be repaired: no keyed session of this chat app went quiet within " + seconds +
		" of this session's start.", tone: sessions.ToneWarn}
}

// Verify orphan repair lists candidates without modifying state during dry run, repairs adoptable orphans
// on execution, and reports Unneeded once only unadoptable orphans remain.
func TestOrphanRepairListsOnADryRunAndRepairsWithout(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	orphanRow(t, st, "far", map[string]any{"user_id": "u9", "started_at": 20000.0, "last_activity_at": 21000.0})
	for range 2 {
		orphanMessage(t, st, "far", 21000)
	}
	far := repairLine{text: "far (chatapp, 2 messages) cannot be repaired: no keyed session of this chat app went quiet within 900s of this " +
		"session's start.", tone: sessions.ToneWarn}
	before := columnsOf(t, st, "live", "stale", "far")
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", DryRun: true}, nil)
	if err != nil {
		t.Fatalf("dry run failed: %v", err)
	}
	repairTold(t, lines, liveTakes, far, repairLine{text: "1 of 2 sessions can be repaired. Re-run without dry run to apply.",
		tone: sessions.ToneGood})
	columnsKept(t, st, before)

	lines, err = maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, nil)
	if err != nil {
		t.Fatalf("repair failed: %v", err)
	}
	repairTold(t, lines, append([]repairLine{liveTakes, far}, liveRepaired...)...)
	incidentRepaired(t, st)
	columnsKept(t, st, map[string]string{"far": before["far"]})

	lines, err = maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, nil)
	repairUnneeded(t, err, "1 session lost its chat identity, and none can be repaired safely.")
	repairTold(t, lines, far)
}

// Verify that GapSeconds overrides the default 900s contiguity window, honoring zero and negative values verbatim.
func TestOrphanRepairTakesTheWindowOfTheRequest(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET started_at = 6000 WHERE id = 'live'`)
	before := columnsOf(t, st, "live", "stale")
	for gap, seconds := range map[int32]string{0: "0s", -5: "-5s", 30: "30s"} {
		lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", GapSeconds: proto.Int32(gap)}, nil)
		repairUnneeded(t, err, "1 session lost its chat identity, and none can be repaired safely.")
		repairTold(t, lines, liveAlone(seconds))
		columnsKept(t, st, before)
	}
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, nil)
	repairUnneeded(t, err, "1 session lost its chat identity, and none can be repaired safely.")
	repairTold(t, lines, liveAlone("900s"))
	columnsKept(t, st, before)
	lines, err = maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default", GapSeconds: proto.Int32(1200)}, nil)
	if err != nil {
		t.Fatalf("repair with 1200s window failed: %v", err)
	}
	repairTold(t, lines, append([]repairLine{liveTakes}, liveRepaired...)...)
	incidentRepaired(t, st)
}

// Verify orphan repair restricts donor matching and reporting to the requested profile.
func TestOrphanRepairKeepsToTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	fencedExec(t, st, `UPDATE sessions SET profile = 'work' WHERE id = 'stale'`)
	before := columnsOf(t, st, "live", "stale")
	for _, profile := range []string{"default", ""} {
		lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: profile}, nil)
		repairUnneeded(t, err, "1 session lost its chat identity, and none can be repaired safely.")
		repairTold(t, lines, liveAlone("900s"))
	}
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "work"}, nil)
	repairUnneeded(t, err, "No chat app session is missing its chat identity.")
	repairTold(t, lines)
	columnsKept(t, st, before)
}

// Verify orphan repair warns when an orphan changes between inspection and adoption without mutating either row.
func TestOrphanRepairTellsOfAnOrphanThatChanged(t *testing.T) {
	t.Parallel()
	st, _ := orphanIncident(t)
	keyed := func(line string) {
		if strings.Contains(line, " adopts chat key ") {
			fencedExec(t, st, `UPDATE sessions SET session_key = 'agent:main:chatapp:dm:8' WHERE id = 'live'`)
		}
	}
	lines, err := maintainedOrphans(t, st, &sessionsv1.MaintainRequest{Profile: "default"}, keyed)
	if err != nil {
		t.Fatalf("repair failed: %v", err)
	}
	repairTold(t, lines, liveTakes, repairLine{text: "live was not repaired because it or stale changed since inspection.", tone: sessions.ToneWarn},
		repairLine{text: "Repaired 0 of 1 session.", tone: sessions.ToneWarn})
	if got := orphanColumns(t, st, "live"); got != "agent:main:chatapp:dm:8||||u7|||||open" {
		t.Fatalf("modified orphan columns = %q", got)
	}
	if got := orphanColumns(t, st, "stale"); !strings.HasSuffix(got, "|"+sessions.EndIdle+"|ended") {
		t.Fatalf("donor columns = %q, want %s|ended suffix", got, sessions.EndIdle)
	}
}

// Verify stores with no orphans return Unneeded without emitting progress lines.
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
