package sessions

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Two stamps of one session at once leave the newer stamp with its own labels, whichever lands first, in every round, and so do the two
// orders one after the other (upstream test_touch_two_touchers_newer_wins_regardless_of_arrival,
// test_touch_two_touchers_repeated_rounds_newer_always_wins)
func TestSessionsContractTheNewerStampWinsARace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	base := time.Now().Add(-time.Hour)
	newest := func(id string, newer time.Time) {
		t.Helper()
		description, provenance, at := activityOf(t, st, id)
		if description != "new" || provenance != sessions.ProvenanceCompressionTimeout || !sameMoment(at, newer) {
			t.Fatalf("the activity of %s is %q from %q at %v, want new from %q at %v", id, description, provenance, at,
				sessions.ProvenanceCompressionTimeout, newer)
		}
	}
	for round := range 10 {
		id := madeSession(t, st)
		older := base.Add(time.Duration(round) * time.Minute)
		newer := older.Add(time.Second)
		failures := make([]error, 2)
		var both sync.WaitGroup
		both.Go(func() { failures[0] = st.Touch(ctx, id, older, "old", sessions.ProvenanceCompression) })
		both.Go(func() { failures[1] = st.Touch(ctx, id, newer, "new", sessions.ProvenanceCompressionTimeout) })
		both.Wait()
		if err := errors.Join(failures...); err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		newest(id, newer)
	}
	for _, newerFirst := range []bool{true, false} {
		id := madeSession(t, st)
		older, newer := base, base.Add(5*time.Second)
		stamps := []func() error{
			func() error { return st.Touch(ctx, id, newer, "new", sessions.ProvenanceCompressionTimeout) },
			func() error { return st.Touch(ctx, id, older, "old", sessions.ProvenanceCompression) },
		}
		if !newerFirst {
			slices.Reverse(stamps)
		}
		for _, stamp := range stamps {
			if err := stamp(); err != nil {
				t.Fatal(err)
			}
		}
		newest(id, newer)
	}
}

// Every provenance of the vocabulary is stored as it is, the spaces around it taken off; a stamp writes no message; and after a clear, a
// stamp at the time the activity already has still changes nothing, because only a later stamp lands (upstream
// test_touch_bounds_description_and_normalizes_provenance, test_touch_stamps_and_labels_then_reads_back, test_clear_labels_keeps_the_stamp)
func TestSessionsContractTouchKeepsEveryProvenanceAndWritesNoMessage(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := madeSession(t, st)
	base := time.Now().Add(-time.Hour)
	for i, provenance := range []string{sessions.ProvenanceUnknown, sessions.ProvenanceCompression, sessions.ProvenanceCompressionTimeout,
		sessions.ProvenanceCompressionCooldown, sessions.ProvenanceCompressionTurnhold} {
		if err := st.Touch(ctx, id, base.Add(time.Duration(i+1)*time.Second), "step", " "+provenance+" "); err != nil {
			t.Fatal(err)
		}
		if _, got, _ := activityOf(t, st, id); got != provenance {
			t.Fatalf("the provenance %q reads %q", provenance, got)
		}
		if _, stored := storedActivity(t, st, id); stored.String != provenance {
			t.Fatalf("the provenance %q is stored as %q", provenance, stored.String)
		}
	}
	if n := fencedText(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id); n != "0" {
		t.Fatalf("the stamps stored %s messages, want none", n)
	}
	if got, err := st.Get(ctx, id); err != nil || got.GetMessages() != 0 {
		t.Fatalf("the stamped session reads %v, %v, want no messages", got, err)
	}

	stamp := base.Add(time.Minute)
	if err := st.Touch(ctx, id, stamp, "compressing", sessions.ProvenanceCompression); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearActivity(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := st.Touch(ctx, id, stamp, "stale", sessions.ProvenanceCompressionCooldown); err != nil {
		t.Fatal(err)
	}
	if description, provenance, at := activityOf(t, st, id); description != "" || provenance != sessions.ProvenanceUnknown || !sameMoment(at, stamp) {
		t.Fatalf("a stamp at the cleared activity's own time left %q from %q at %v, want none from unknown at %v", description, provenance, at,
			stamp)
	}
}

// A mark covers the whole conversation from any session of it: an archive marks every session and its removal clears every one, and the
// watchers hear of every session of the conversation, the marked one first; a branch made from the conversation keeps its own marks;
// pinning marks every session and shows a hidden conversation again, and taking the pin off hides nothing again; and a mark of an id the
// store does not have is not found and creates nothing (upstream test_archive_propagates_across_compression_lineage,
// test_archive_does_not_cross_non_compression_edges, test_pin_clears_hidden_and_propagates, test_missing_id_write_surfaces_report_failure)
func TestSessionsContractMarksCoverTheWholeConversation(t *testing.T) {
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	root, tip := madeSession(t, st), madeSession(t, st)
	joinConversation(t, st, root, tip)
	fencedExec(t, st, `UPDATE sessions SET started_at = CASE WHEN id = ? THEN 1 ELSE 2 END WHERE id IN (?, ?)`, root, root, tip)
	fencedExec(t, st, `UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, root)
	branch := storedSession(t, st, &sessionsv1.Session{ParentId: tip, Relation: sessions.RelationBranch})
	marks := func(id string) [3]bool {
		t.Helper()
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return [3]bool{got.GetArchived(), got.GetPinned(), got.GetHidden()}
	}
	mark := func(request *sessionsv1.MarkRequest) {
		t.Helper()
		if _, err := st.Mark(ctx, request); err != nil {
			t.Fatal(err)
		}
	}
	both := func(want [3]bool, what string) {
		t.Helper()
		for _, id := range []string{root, tip} {
			if got := marks(id); got != want {
				t.Fatalf("%s: %s reads archived, pinned, hidden %v, want %v", what, id, got, want)
			}
		}
	}

	changes, stop := st.Subscribe()
	defer stop()
	mark(&sessionsv1.MarkRequest{Id: tip, Archived: new(true)})
	if told := changeOf(t, changes); !slices.Equal(told, []string{tip, root}) {
		t.Fatalf("the archive told the watchers of %v, want %s then %s", told, tip, root)
	}
	both([3]bool{true, false, false}, "an archive of the tip")
	if got := marks(branch); got != [3]bool{} {
		t.Fatalf("the archive reached the branch: %v", got)
	}
	mark(&sessionsv1.MarkRequest{Id: root, Archived: new(false)})
	both([3]bool{}, "the archive taken off from the first session")

	mark(&sessionsv1.MarkRequest{Id: root, Hidden: new(true)})
	both([3]bool{false, false, true}, "a hidden mark")
	mark(&sessionsv1.MarkRequest{Id: root, Pinned: new(true)})
	both([3]bool{false, true, false}, "a pin of a hidden conversation")
	mark(&sessionsv1.MarkRequest{Id: root, Pinned: new(false)})
	both([3]bool{}, "the pin taken off")
	if got := marks(branch); got != [3]bool{} {
		t.Fatalf("the marks reached the branch: %v", got)
	}

	for _, request := range []*sessionsv1.MarkRequest{{Id: "sessions-missing", Archived: new(true)}, {Id: "sessions-missing", Pinned: new(true)},
		{Id: "sessions-missing", Hidden: new(true)}, {Id: "sessions-missing", Read: true}} {
		if _, err := st.Mark(ctx, request); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("a mark %v of an id the store does not have gave %v, want not found", request, err)
		}
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a mark made the missing session: %v", err)
	}
}

// The yolo mark rides the session record: a new session has none, a change sets and clears it and leaves the model settings as they are,
// and a change of an id the store does not have is not found and creates nothing (upstream test_yolo_round_trip_and_false_on_absence)
func TestSessionsContractYoloRoundTrips(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", `{"keep":1}`)
	yolo := func() bool {
		t.Helper()
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetYolo()
	}
	if yolo() {
		t.Fatal("a new session reads yolo")
	}
	for _, want := range []bool{true, false} {
		if err := st.Update(ctx, id, sessions.Change{Yolo: &want}); err != nil {
			t.Fatal(err)
		}
		if got := yolo(); got != want || settingOf(t, st, id, "keep") != "1" {
			t.Fatalf("after a change to yolo %t the session reads yolo %t with keep %s", want, got, settingOf(t, st, id, "keep"))
		}
	}
	on := true
	if err := st.Update(ctx, "sessions-missing", sessions.Change{Yolo: &on}); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a change of an id the store does not have gave %v, want not found", err)
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("a change made the missing session: %v", err)
	}
}
