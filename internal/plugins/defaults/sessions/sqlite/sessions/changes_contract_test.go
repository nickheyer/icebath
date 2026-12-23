package sessions

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	approvalsconfig "github.com/lotekrelay/icebath/v2/internal/approvals/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Concurrent and sequential Touch updates converge on the newer timestamp regardless of arrival order
// (upstream test_touch_two_touchers_newer_wins_regardless_of_arrival and
// test_touch_two_touchers_repeated_rounds_newer_always_wins).
func TestSessionsContractTheNewerStampWinsARace(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	base := time.Now().Add(-time.Hour)
	newest := func(id string, newer time.Time) {
		t.Helper()
		description, provenance, at := activityOf(t, st, id)
		if description != "new" || provenance != sessions.ProvenanceCompressionTimeout || !sameMoment(at, newer) {
			t.Fatalf("activity for %s = %q from %q at %v, want new from %q at %v", id, description, provenance, at,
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

// Touch preserves normalized provenance values, creates no messages, and rejects non-advancing timestamps after ClearActivity
// (upstream test_touch_bounds_description_and_normalizes_provenance, test_touch_stamps_and_labels_then_reads_back,
// test_clear_labels_keeps_the_stamp).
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
			t.Fatalf("provenance %q read back as %q", provenance, got)
		}
		if _, stored := storedActivity(t, st, id); stored.String != provenance {
			t.Fatalf("provenance %q stored as %q", provenance, stored.String)
		}
	}
	if n := fencedText(t, st, `SELECT COUNT(*) FROM messages WHERE session_id = ?`, id); n != "0" {
		t.Fatalf("Touch created %s messages, want 0", n)
	}
	if got, err := st.Get(ctx, id); err != nil || got.GetMessages() != 0 {
		t.Fatalf("stamped session = %v, %v, want 0 messages", got, err)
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
		t.Fatalf("non-advancing Touch after clear = %q from %q at %v, want empty unknown at %v", description, provenance, at,
			stamp)
	}
}

// Mark propagates archived, pinned, and hidden flags across compaction lineages (without crossing branches),
// clears hidden when pinned, and returns ErrNotFound for missing sessions
// (upstream test_archive_propagates_across_compression_lineage, test_archive_does_not_cross_non_compression_edges,
// test_pin_clears_hidden_and_propagates, test_missing_id_write_surfaces_report_failure).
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
				t.Fatalf("%s: %s flags = %v, want %v", what, id, got, want)
			}
		}
	}

	changes, stop := st.Subscribe()
	defer stop()
	mark(&sessionsv1.MarkRequest{Id: tip, Archived: new(true)})
	if told := changeOf(t, changes); !slices.Equal(told, []string{tip, root}) {
		t.Fatalf("archive notified watchers with %v, want [%s %s]", told, tip, root)
	}
	both([3]bool{true, false, false}, "archive tip")
	if got := marks(branch); got != [3]bool{} {
		t.Fatalf("archive leaked to branch: %v", got)
	}
	mark(&sessionsv1.MarkRequest{Id: root, Archived: new(false)})
	both([3]bool{}, "unarchive root")

	mark(&sessionsv1.MarkRequest{Id: root, Hidden: new(true)})
	both([3]bool{false, false, true}, "hide lineage")
	mark(&sessionsv1.MarkRequest{Id: root, Pinned: new(true)})
	both([3]bool{false, true, false}, "pin unhidden lineage")
	mark(&sessionsv1.MarkRequest{Id: root, Pinned: new(false)})
	both([3]bool{}, "unpin lineage")
	if got := marks(branch); got != [3]bool{} {
		t.Fatalf("marks leaked to branch: %v", got)
	}

	for _, request := range []*sessionsv1.MarkRequest{{Id: "sessions-missing", Archived: new(true)}, {Id: "sessions-missing", Pinned: new(true)},
		{Id: "sessions-missing", Hidden: new(true)}, {Id: "sessions-missing", Read: true}} {
		if _, err := st.Mark(ctx, request); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("Mark(%v) on missing session = %v, want ErrNotFound", request, err)
		}
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Mark created missing session: %v", err)
	}
}

// A session's approval mode starts empty, takes manual, smart, off and empty again without touching model_config, refuses anything
// else, and a missing session answers ErrNotFound (upstream test_yolo_round_trip_and_false_on_absence, for the mode that replaced the
// flag).
func TestSessionsContractApprovalModeRoundTrips(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	id := configSession(t, st, "", `{"keep":1}`)
	mode := func() string {
		t.Helper()
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.GetApprovalMode()
	}
	if got := mode(); got != "" {
		t.Fatalf("new session has approval mode %q, want none", got)
	}
	for _, want := range []string{approvalsconfig.Manual, approvalsconfig.Smart, approvalsconfig.Off, ""} {
		if err := st.Update(ctx, id, sessions.Change{ApprovalMode: &want}); err != nil {
			t.Fatal(err)
		}
		if got := mode(); got != want || settingOf(t, st, id, "keep") != "1" {
			t.Fatalf("approval mode %q keep=%s, want %q and 1", got, settingOf(t, st, id, "keep"), want)
		}
	}
	never := "never"
	if err := st.Update(ctx, id, sessions.Change{ApprovalMode: &never}); err == nil || mode() != "" {
		t.Fatalf("Update with approval mode %q = %v and left %q, want a refusal and no change", never, err, mode())
	}
	off := approvalsconfig.Off
	if err := st.Update(ctx, "sessions-missing", sessions.Change{ApprovalMode: &off}); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Update on missing session = %v, want ErrNotFound", err)
	}
	if _, err := st.Get(ctx, "sessions-missing"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("Update created missing session: %v", err)
	}
}
