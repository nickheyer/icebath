package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// compressionStore opens a store with a test session this process runs, holding the given messages, and returns the store, the session
// id and functions that run one statement in a write and read one row
func compressionStore(t *testing.T, config string, messages ...*sessionsv1.Message) (*store, string, func(string, ...any), func(string, ...any) *sql.Row) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	created, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", ModelConfig: config}, messages...)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Own(ctx, created.GetId()); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if err := st.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, query, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	row := func(query string, args ...any) *sql.Row {
		t.Helper()
		db, done, err := st.read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		return db.QueryRowContext(ctx, query, args...)
	}
	return st, created.GetId(), exec, row
}

// compressionRevision returns the transcript revision the store has for the session now
func compressionRevision(t *testing.T, st *store, id string) int64 {
	t.Helper()
	_, _, revision, err := st.TranscriptMark(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

// compressionSummary returns the first message of a compaction or a continuation
func compressionSummary(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Summary: true}
}

// A continuation is published whole in one write: the parent ends for compression and lets its owner go, the continuation takes the
// parent's record, settings, title, notices and messages, and counts the compression (upstream publish_compression_child)
func TestContinuePublishesTheContinuationWhole(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, row := compressionStore(t, `{"_settings":{"model":"model-a"},"_goal":{"goal":"ship it","status":"active"}}`,
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hello"})
	exec(`UPDATE sessions SET project_id = 'p1', transport_profile = 'tp', billing_mode = 'plan', title = 'Plans', title_source = 'user' WHERE id = ?`,
		parent)
	exec(`INSERT INTO session_notes (session_id, after_id, text, created_at) VALUES (?, 0, 'note', 1)`, parent)
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{Model: "model-b"}, []*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	if child.GetRelation() != sessions.RelationContinuation || child.GetParentId() != parent || child.GetModel() != "model-b" ||
		child.GetTitle() != "Plans" || child.GetOwner().GetProcess() != st.self() {
		t.Fatalf("the continuation is %v", child)
	}
	var reason, owner, project, profile, mode, title string
	var compressions int
	if err := row(`SELECT p.end_reason, p.owner, c.project_id, c.transport_profile, c.billing_mode, COALESCE(p.title, ''), c.compressions
		FROM sessions p JOIN sessions c ON c.parent_session_id = p.id WHERE p.id = ?`, parent).Scan(&reason, &owner, &project, &profile, &mode, &title,
		&compressions); err != nil {
		t.Fatal(err)
	}
	if reason != sessions.EndCompression || owner != "" || project != "p1" || profile != "tp" || mode != "plan" || title != "" || compressions != 1 {
		t.Fatalf("parent end %q owner %q, child project %q transport %q mode %q, parent title %q, compressions %d", reason, owner, project, profile,
			mode, title, compressions)
	}
	var notes, active int
	if err := row(`SELECT (SELECT COUNT(*) FROM session_notes WHERE session_id = ?1), (SELECT COUNT(*) FROM messages WHERE session_id = ?1 AND active = 1)`,
		child.GetId()).Scan(&notes, &active); err != nil {
		t.Fatal(err)
	}
	if notes != 1 || active != 1 || child.GetMessages() != 1 {
		t.Fatalf("the continuation has %d notes, %d active messages and counts %d", notes, active, child.GetMessages())
	}
	// The standing goal goes on in the continuation, inside the same write, and the parent no longer holds it (defect 7.4)
	var held map[string]json.RawMessage
	if err := json.Unmarshal([]byte(child.GetModelConfig()), &held); err != nil || !standingGoal(held[goalKey]) || held["_settings"] == nil {
		t.Fatalf("the continuation has the settings %s", child.GetModelConfig())
	}
	left, err := st.Get(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	var kept map[string]json.RawMessage
	if err := json.Unmarshal([]byte(left.GetModelConfig()), &kept); err != nil || kept[goalKey] != nil || kept["_settings"] == nil {
		t.Fatalf("the parent kept the settings %s", left.GetModelConfig())
	}
}

// A goal that is cleared, and a goal the continuation is given, stay where they are (upstream _migrate_worker_automation)
func TestContinueLeavesAGoalThatDoesNotMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	cleared := `{"_goal":{"goal":"old","status":"cleared"}}`
	st, parent, _, _ := compressionStore(t, cleared)
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatal(err)
	}
	left, err := st.Get(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	if left.GetModelConfig() != cleared || child.GetModelConfig() != cleared {
		t.Fatalf("a cleared goal moved: parent %s, continuation %s", left.GetModelConfig(), child.GetModelConfig())
	}
	st, parent, _, _ = compressionStore(t, `{"_goal":{"goal":"mine","status":"active"}}`)
	own := `{"_goal":{"goal":"theirs","status":"paused"}}`
	child, err = st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{ModelConfig: own}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatal(err)
	}
	if left, err = st.Get(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if child.GetModelConfig() != own || left.GetModelConfig() != `{"_goal":{"goal":"mine","status":"active"}}` {
		t.Fatalf("a continuation with its own goal: parent %s, continuation %s", left.GetModelConfig(), child.GetModelConfig())
	}
	if _, err := st.Continue(ctx, parent, 0, &sessionsv1.Session{ModelConfig: "[]"}, []*sessionsv1.Message{compressionSummary("s")}); err == nil {
		t.Fatal("settings that are not an object were taken")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Fatalf("settings that are not an object were refused with %v", err)
	}
}

// The refusals of a publication: an empty handoff, a parent ended at a boundary, a parent already continued and a taken child id; an end
// no person chose gives way (upstream test_compression_lineage_guard.py)
func TestContinueRefusals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, _ := compressionStore(t, "")
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, nil); !errors.Is(err, fault.ErrCompressionPublishRefused) {
		t.Fatalf("an empty handoff = %v", err)
	}
	exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndReset, parent)
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")}); !errors.Is(err,
		fault.ErrCompressionPublishRefused) {
		t.Fatalf("a parent ended at a boundary = %v", err)
	}
	exec(`UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndImported, parent)
	other, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{Id: other.GetId()}, []*sessionsv1.Message{compressionSummary("s")}); !errors.Is(
		err, fault.ErrConflict) {
		t.Fatalf("a taken child id = %v", err)
	}
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatalf("a parent that arrived ended was not continued: %v", err)
	}
	if child.GetParentId() != parent {
		t.Fatalf("the continuation has the parent %q", child.GetParentId())
	}
	if err := st.Own(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")}); !errors.Is(err,
		sessions.ErrStale) {
		t.Fatalf("a parent continued twice = %v", err)
	}
}

// A continuation that carries a message for the model alone also carries the row a person is shown for it, folded, right after it, with
// the slot of the copy (design 3.31a)
func TestContinueCarriesTheShownBodyOfAModelOnlyCopy(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	original := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "the long original"}
	st, parent, _, row := compressionStore(t, "", original)
	stored, err := st.Messages(ctx, parent, sessions.Model)
	if err != nil || len(stored) != 1 {
		t.Fatalf("stored %v: %v", stored, err)
	}
	shortened := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Uid: stored[0].GetUid(), ModelOnly: true}
	if err := st.Compact(ctx, parent, stored[0].GetId(), compressionRevision(t, st, parent), []*sessionsv1.Message{compressionSummary("before"), shortened}, nil,
		nil); err != nil {
		t.Fatal(err)
	}
	carried := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "short", Uid: stored[0].GetUid(), ModelOnly: true}
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("after"), carried})
	if err != nil {
		t.Fatal(err)
	}
	var text string
	var active, compacted, modelOnly int
	var slot sql.NullInt64
	if err := row(`SELECT content, active, compacted, model_only, display_slot FROM messages WHERE session_id = ? AND message_uid = ? AND model_only = 0`,
		child.GetId(), carried.GetUid()).Scan(&text, &active, &compacted, &modelOnly, &slot); err != nil {
		t.Fatal(err)
	}
	if text != "the long original" || active != 0 || compacted != 1 || !slot.Valid || slot.Int64 != carried.GetId() {
		t.Fatalf("the carried row is %q active %d compacted %d slot %v, the copy is %d", text, active, compacted, slot, carried.GetId())
	}
	shown, err := st.Messages(ctx, child.GetId(), sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shown, func(m *sessionsv1.Message) bool { return m.GetText() == "the long original" }) {
		t.Fatalf("the continuation shows %v", shown)
	}
}

// Messages the parent stored past the watermark, up to the ceiling, follow the handoff in the continuation, copied with every column, and
// the originals stay in the closed parent; the summary lock is checked and can be renewed first (upstream publish watermark and lease)
func TestContinueCopiesTheTailAndChecksTheLease(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, row := compressionStore(t, "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "read"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "late"}, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "flushed"})
	stored, err := st.Messages(ctx, parent, sessions.Model)
	if err != nil || len(stored) != 3 {
		t.Fatalf("stored %v: %v", stored, err)
	}
	exec(`UPDATE messages SET observed = 1, display_metadata = '{"error_surface":"x"}' WHERE id = ?`, stored[1].GetId())
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'p:1', 1, 2)`, parent)
	publish := func(refresh bool) (string, error) {
		var child string
		err := st.write(ctx, func(tx *sql.Tx) error {
			var err error
			watermark, ceiling := stored[0].GetId(), stored[1].GetId()
			child, err = st.continueTx(ctx, tx, publication{parent: parent, messages: []*sessionsv1.Message{compressionSummary("s")}, holder: "p:1", lease: true,
				refresh: refresh, ttl: time.Minute, watermark: &watermark, ceiling: &ceiling})
			return err
		})
		return child, err
	}
	if _, err := publish(false); !errors.Is(err, fault.ErrCompressionBusy) {
		t.Fatalf("an expired lease = %v", err)
	}
	child, err := publish(true)
	if err != nil {
		t.Fatalf("a renewed lease = %v", err)
	}
	var count, observed int
	var metadata, text string
	if err := row(`SELECT COUNT(*), MAX(observed), MAX(COALESCE(display_metadata, '')), GROUP_CONCAT(content, '|' ORDER BY id) FROM messages
		WHERE session_id = ? AND active = 1`, child).Scan(&count, &observed, &metadata, &text); err != nil {
		t.Fatal(err)
	}
	if count != 2 || observed != 1 || metadata != `{"error_surface":"x"}` || text != "s|late" {
		t.Fatalf("the continuation holds %d rows %q, observed %d, metadata %q", count, text, observed, metadata)
	}
	var left int
	if err := row(`SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 1`, parent).Scan(&left); err != nil || left != 3 {
		t.Fatalf("the parent keeps %d active rows: %v", left, err)
	}
}

// A publication under a lease its holder does not have is refused as busy before anything about the parent is read: also for a parent
// the store does not have and for a summary that hands nothing over, and it writes nothing (upstream
// test_publication_checks_lease_before_missing_parent_and_handoff)
func TestContinueChecksTheLeaseFirst(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, list := range [][]*sessionsv1.Message{nil, {compressionSummary("so far")}} {
		err := st.write(ctx, func(tx *sql.Tx) error {
			_, err := st.continueTx(ctx, tx, publication{parent: "missing", child: "child", messages: list, holder: "foreign", lease: true})
			return err
		})
		if !errors.Is(err, fault.ErrCompressionBusy) {
			t.Errorf("a publication of %d messages under a lease it does not hold is refused with %v, want busy", len(list), err)
		}
		if got, err := st.Get(ctx, "child"); err == nil && got != nil {
			t.Errorf("the refused publication stored the continuation %v", got)
		}
	}
}

// A publication for a parent the store does not have, or for no parent at all, is refused as a parent precondition before its summary is
// looked at, and stores nothing (upstream test_publish_unknown_parent_is_refused, test_publish_input_shape_refusals_touch_nothing and the
// first case of test_publication_preserves_native_refusal)
func TestContinueRefusesAParentTheStoreDoesNotHave(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, parent := range []string{"missing", ""} {
		for _, list := range [][]*sessionsv1.Message{nil, {compressionSummary("s")}} {
			if _, err := st.Continue(ctx, parent, 0, &sessionsv1.Session{Id: "child"}, list); !errors.Is(err, fault.ErrCompressionPublishRefused) {
				t.Errorf("a publication for the parent %q with %d messages = %v, want refused", parent, len(list), err)
			}
			if _, err := st.Get(ctx, "child"); !errors.Is(err, sessions.ErrNotFound) {
				t.Errorf("a refused publication for the parent %q stored the continuation: %v", parent, err)
			}
		}
	}
}

// Two publications racing under one summary lock: the holder's lands and the other is refused as busy whatever their order, also after
// the holder's publication closed the parent and let its owner go (upstream test_two_fenced_publishers_only_the_lease_holder_lands)
func TestFencedPublicationsRaceToTheLockHolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, _ := compressionStore(t, "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "turn 0"})
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'holder-a', 1, 9e9)`, parent)
	publish := func(child, holder string) func() error {
		return func() error {
			return st.write(ctx, func(tx *sql.Tx) error {
				_, err := st.continueTx(ctx, tx, publication{parent: parent, child: child, messages: []*sessionsv1.Message{compressionSummary("s")},
					holder: holder, lease: true, refresh: true, ttl: time.Minute})
				return err
			})
		}
	}
	errs := lineageRace(publish("from-a", "holder-a"), publish("from-b", "holder-b"))
	if errs[0] != nil || !errors.Is(errs[1], fault.ErrCompressionBusy) {
		t.Fatalf("the holder's publication = %v and the other's = %v, want the holder's landed and the other busy", errs[0], errs[1])
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != "from-a" {
		t.Fatalf("Tip(%s) = %q, %v, want the holder's continuation", parent, tip, err)
	}
	if _, err := st.Get(ctx, "from-b"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("the busy publication stored its continuation: %v", err)
	}
}

// A continuation takes the folder, surface and profile given for it, and the parent's for each one not given (upstream
// test_publish_child_cwd_falls_back_to_the_parent and the child's own source and profile of publish_compression_child)
func TestContinueTakesTheFactsGivenForIt(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, given := range []*sessionsv1.Session{{Directory: "/own", Surface: "Telegram", Profile: "work"}, {}} {
		st, parent, exec, _ := compressionStore(t, "")
		exec(`UPDATE sessions SET cwd = '/parent/cwd', surface = 'tui' WHERE id = ?`, parent)
		child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), given, []*sessionsv1.Message{compressionSummary("s")})
		if err != nil {
			t.Fatal(err)
		}
		folder, surface, profile := "/parent/cwd", "tui", "default"
		if given.GetDirectory() != "" {
			folder, surface, profile = "/own", "telegram", "work"
		}
		if child.GetDirectory() != folder || child.GetSurface() != surface || child.GetProfile() != profile {
			t.Fatalf("given %v the continuation has the folder %q, the surface %q and the profile %q", given, child.GetDirectory(), child.GetSurface(),
				child.GetProfile())
		}
	}
}

// A continuation of a conversation that only the idle sweep archived brings it back, and one a person archived stays archived
func TestContinueUnarchivesASweptConversation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	for _, swept := range []bool{true, false} {
		st, parent, exec, _ := compressionStore(t, "")
		exec(`UPDATE sessions SET archived = 1, auto_archived = ? WHERE id = ?`, boolInt(swept), parent)
		child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
		if err != nil {
			t.Fatal(err)
		}
		left, err := st.Get(ctx, parent)
		if err != nil {
			t.Fatal(err)
		}
		if child.GetArchived() == swept || left.GetArchived() == swept || child.GetAutoArchived() {
			t.Fatalf("swept %v: the continuation is archived %v (auto %v), the parent %v", swept, child.GetArchived(), child.GetAutoArchived(),
				left.GetArchived())
		}
	}
}

// A summary's continuation of a local conversation moves the conversation's receipt and route to the continuation in the same write, so
// the receipt's lineage validates without an adoption, and a session that is no local conversation continues with no receipt written
// (upstream publish_compression_child, advance_local_target)
func TestContinueMovesTheReceiptOfALocalConversation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, other, _, _ := compressionStore(t, "")
	binding := localBinding("req-continue")
	reservedLocal(t, st, begunEpoch(t, st, "local"), binding)
	if err := st.Own(ctx, binding.Session); err != nil {
		t.Fatal(err)
	}
	child, err := st.Continue(ctx, binding.Session, compressionRevision(t, st, binding.Session), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	facet := bindings{st}
	receipt, err := facet.Receipt(ctx, binding.Session)
	if err != nil || receipt.Target() != child.GetId() || !slices.Equal(receipt.Lineage, []string{binding.Session, child.GetId()}) {
		t.Fatalf("after the continuation the receipt is %+v (%v), want it on %s", receipt, err, child.GetId())
	}
	if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != child.GetId() {
		t.Fatalf("ValidateLineage of the moved receipt = %q, %v", tip, err)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = ?`, binding.Route); got !=
		child.GetId() {
		t.Fatalf("the route targets %q, want the continuation %s", got, child.GetId())
	}
	receipts := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`)
	if _, err := st.Continue(ctx, other, compressionRevision(t, st, other), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far")}); err != nil {
		t.Fatalf("a session that is no local conversation was not continued: %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`); n != receipts {
		t.Fatalf("continuing a session that is no local conversation wrote receipts: %d, want %d", n, receipts)
	}
}

// The inputs queued for a session that Continue continues wait for the continuation, moved in the same write: every sender's, each with
// its id, its request id and its place in the queue, a lineage that starts at the continuation and a digest keyed to it, so an exact
// retry sent to the continuation answers the moved input, and the runtime revision of each session moves once. The input of the turn
// that runs stays with the session it was admitted to and settles there, and the continuation then claims the moved inputs in order. A
// queue that waits behind an input of unknown outcome stays where it is, and a publication that does not rehome, as the summary a worker
// or a local conversation publishes, leaves the queue with the session its inputs were admitted to (upstream rehome_queued_inputs,
// test_rotation_preserves_admission_identity_and_lost_ack_fifo)
func TestContinueMovesTheWaitingInputsToTheContinuation(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	revisionOf := `SELECT runtime_revision FROM sessions WHERE id = ?`
	st, parent, _, _ := compressionStore(t, "")
	epoch := begunEpoch(t, st, "continue")
	l := ledger{st}
	turn := admAdmit(t, l, admInput(epoch, parent, "turn", "first"), true)
	claimed := admClaim(t, l, epoch, parent, turn.ID)
	next := admAdmit(t, l, admInput(epoch, parent, "next", "second"), true)
	chat := admInput(epoch, parent, "later", "third")
	chat.Principal = authority.PrincipalMessaging.With("telegram")
	later := admAdmit(t, l, chat, true)
	before := admNumber(t, st, revisionOf, parent)
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatal(err)
	}
	moved, err := l.List(ctx, child.GetId(), true)
	if err != nil || len(moved) != 2 || moved[0].ID != next.ID || moved[0].Seq != next.Seq || moved[0].Request != "next" ||
		moved[1].ID != later.ID || moved[1].Seq != later.Seq || moved[1].Principal != chat.Principal {
		t.Fatalf("the continuation holds %+v, %v, want the inputs %s and %s in order", moved, err, next.ID, later.ID)
	}
	if left, err := l.List(ctx, parent, true); err != nil || len(left) != 1 || left[0].ID != turn.ID || left[0].Status != authority.AdmissionStarted {
		t.Fatalf("the parent holds %+v, %v, want the started input %s alone", left, err, turn.ID)
	}
	for _, id := range []string{next.ID, later.ID} {
		if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = ?`, id); lineage != `["`+child.GetId()+`"]` {
			t.Fatalf("the moved input %s has the lineage %s", id, lineage)
		}
	}
	if replay := admAdmit(t, l, admInput(epoch, child.GetId(), "next", "second"), false); replay.ID != next.ID {
		t.Fatalf("the retry of a moved input answered %+v", replay)
	}
	if revision := admNumber(t, st, revisionOf, parent); revision != before+1 {
		t.Fatalf("the parent is at revision %d after the move, want %d", revision, before+1)
	}
	if revision := admNumber(t, st, revisionOf, child.GetId()); revision != 1 {
		t.Fatalf("the continuation is at revision %d after the move, want 1", revision)
	}
	admSettle(t, l, claimed)
	admClaim(t, l, epoch, child.GetId(), next.ID)

	st, parent, _, _ = compressionStore(t, "")
	epoch = begunEpoch(t, st, "unknown")
	l = ledger{st}
	cut := admAdmit(t, l, admInput(epoch, parent, "cut", "first"), true)
	claimed = admClaim(t, l, epoch, parent, cut.ID)
	if _, err := l.MarkUnknown(ctx, claimed.Fence(), cut.ID, nil); err != nil {
		t.Fatal(err)
	}
	waiting := admAdmit(t, l, admInput(epoch, parent, "waiting", "second"), true)
	before = admNumber(t, st, revisionOf, parent)
	child, err = st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far")})
	if err != nil {
		t.Fatalf("a session whose queue waits behind an input of unknown outcome was not continued: %v", err)
	}
	if left, err := l.List(ctx, parent, true); err != nil || len(left) != 2 || left[0].ID != cut.ID || left[1].ID != waiting.ID {
		t.Fatalf("the parent holds %+v, %v, want the unknown input and the input behind it", left, err)
	}
	if moved, err := l.List(ctx, child.GetId(), true); err != nil || len(moved) != 0 {
		t.Fatalf("a queue behind an input of unknown outcome moved %+v, %v", moved, err)
	}
	if revision := admNumber(t, st, revisionOf, parent); revision != before {
		t.Fatalf("the parent moved to revision %d with nothing moved, want %d", revision, before)
	}

	st, parent, _, _ = compressionStore(t, "")
	l = ledger{st}
	kept := admAdmit(t, l, admInput(begunEpoch(t, st, "kept"), parent, "kept", "first"), true)
	var continuation string
	if err := st.write(ctx, func(tx *sql.Tx) error {
		var err error
		continuation, err = st.continueTx(ctx, tx, publication{parent: parent, messages: []*sessionsv1.Message{compressionSummary("so far")}})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if left, err := l.List(ctx, parent, true); err != nil || len(left) != 1 || left[0].ID != kept.ID {
		t.Fatalf("a publication that does not rehome left the parent holding %+v, %v", left, err)
	}
	if moved, err := l.List(ctx, continuation, true); err != nil || len(moved) != 0 {
		t.Fatalf("a publication that does not rehome moved %+v, %v", moved, err)
	}
}

// A message stored while the summary was made moves behind the compaction whole, keeping every column, at the place of its message
// (defect 7.17)
func TestCompactMovesLaterMessagesWhole(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, exec, row := compressionStore(t, "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "one"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "later"})
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored %v: %v", stored, err)
	}
	exec(`UPDATE messages SET observed = 1, display_metadata = '{"error_surface":"y"}', admission = 'a1' WHERE id = ?`, stored[1].GetId())
	if err := st.Compact(ctx, id, stored[0].GetId(), compressionRevision(t, st, id), []*sessionsv1.Message{compressionSummary("sum")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	var observed int
	var metadata, admission string
	var slot sql.NullInt64
	if err := row(`SELECT observed, display_metadata, admission, display_slot FROM messages WHERE session_id = ? AND active = 1 AND content = 'later'`,
		id).Scan(&observed, &metadata, &admission, &slot); err != nil {
		t.Fatal(err)
	}
	if observed != 1 || metadata != `{"error_surface":"y"}` || admission != "a1" || !slot.Valid || slot.Int64 != stored[1].GetId() {
		t.Fatalf("the moved copy has observed %d, metadata %q, admission %q, slot %v", observed, metadata, admission, slot)
	}
	var removed int
	if err := row(`SELECT COUNT(*) FROM messages WHERE id = ? AND active = 0 AND compacted = 0`, stored[1].GetId()).Scan(&removed); err != nil || removed != 1 {
		t.Fatalf("the moved original is not marked removed: %v", err)
	}
}

// reactedRow returns the one message of the list that holds the text, and fails the test when the list holds it on no row or on more
func reactedRow(t *testing.T, list []*sessionsv1.Message, text string) *sessionsv1.Message {
	t.Helper()
	var found []*sessionsv1.Message
	for _, m := range list {
		if m.GetText() == text {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("the list shows %q on %d rows: %v", text, len(found), list)
	}
	return found[0]
}

// reactionsOn counts the reactions the store keeps on the row
func reactionsOn(t *testing.T, row func(string, ...any) *sql.Row, message int64) int {
	t.Helper()
	var n int
	if err := row(`SELECT COUNT(*) FROM message_reactions WHERE message_id = ?`, message).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A message a compaction moves behind its messages keeps its reactions on the copy a person is shown, and so does a stored message the
// compaction's tail carries over, so a display read shows them and the reactions not told yet are told once on the row shown (upstream
// test_row_snapshot_contract.py, the clone carries the original's reactions)
func TestAMovedMessageKeepsItsReactions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, row := compressionStore(t, "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a"})
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored %v: %v", stored, err)
	}
	if _, _, err := st.React(ctx, id, stored[1].GetId(), "+1", "user"); err != nil {
		t.Fatal(err)
	}
	if err := st.Compact(ctx, id, stored[0].GetId(), compressionRevision(t, st, id), []*sessionsv1.Message{compressionSummary("sum")}, nil, nil); err != nil {
		t.Fatal(err)
	}
	shown, err := st.Messages(ctx, id, sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	moved := reactedRow(t, shown, "a")
	if moved.GetId() == stored[1].GetId() || len(moved.GetReactions()) != 1 || moved.GetReactions()[0].GetEmoji() != "+1" ||
		moved.GetReactions()[0].GetAuthor() != "user" {
		t.Fatalf("the moved message shows as row %d with the reactions %v", moved.GetId(), moved.GetReactions())
	}
	if n := reactionsOn(t, row, stored[1].GetId()); n != 0 {
		t.Errorf("the removed original keeps %d reactions", n)
	}
	told, err := st.UnseenReactions(ctx, id, "user")
	if err != nil || len(told) != 1 || told[0].GetMessage() != moved.GetId() {
		t.Fatalf("the reactions told are %v, %v, want the one on row %d", told, err, moved.GetId())
	}
	if again, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(again) != 0 {
		t.Errorf("the reactions told a second time are %v, %v", again, err)
	}
	// The tail of a compaction carries the moved message over: its stored row is taken back, and its reactions go with the tail's row
	if _, _, err := st.React(ctx, id, moved.GetId(), "heart", "user"); err != nil {
		t.Fatal(err)
	}
	kept := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a", Uid: moved.GetUid()}
	revision := compressionRevision(t, st, id)
	if err := st.write(ctx, func(tx *sql.Tx) error {
		return st.compactTx(ctx, tx, compaction{session: id, through: moved.GetId(), revision: &revision,
			messages: []*sessionsv1.Message{compressionSummary("sum again"), kept}, tail: 1})
	}); err != nil {
		t.Fatal(err)
	}
	if shown, err = st.Messages(ctx, id, sessions.Display); err != nil {
		t.Fatal(err)
	}
	carried := reactedRow(t, shown, "a")
	if carried.GetId() != kept.GetId() || len(carried.GetReactions()) != 1 || carried.GetReactions()[0].GetEmoji() != "heart" ||
		reactionsOn(t, row, moved.GetId()) != 0 {
		t.Fatalf("the tail's row %d shows as row %d with the reactions %v", kept.GetId(), carried.GetId(), carried.GetReactions())
	}
}

// A continuation shows the reactions on the messages it carries on its own copies, and the reactions not told yet are told once over the
// lineage (upstream test_row_snapshot_contract.py, the clone carries the original's reactions)
func TestAContinuationShowsTheReactionsOfWhatItCarries(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, _, row := compressionStore(t, "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "q"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a"})
	stored, err := st.Messages(ctx, parent, sessions.Model)
	if err != nil || len(stored) != 2 {
		t.Fatalf("stored %v: %v", stored, err)
	}
	if _, _, err := st.React(ctx, parent, stored[1].GetId(), "+1", "user"); err != nil {
		t.Fatal(err)
	}
	carried := &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a", Uid: stored[1].GetUid()}
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far"), carried})
	if err != nil {
		t.Fatal(err)
	}
	shown, err := st.Conversation(ctx, child.GetId(), sessions.Display, true)
	if err != nil {
		t.Fatal(err)
	}
	copied := reactedRow(t, shown, "a")
	if copied.GetId() != carried.GetId() || len(copied.GetReactions()) != 1 || copied.GetReactions()[0].GetEmoji() != "+1" {
		t.Fatalf("the continuation shows the message as row %d with the reactions %v, want row %d", copied.GetId(), copied.GetReactions(),
			carried.GetId())
	}
	if n := reactionsOn(t, row, stored[1].GetId()); n != 0 {
		t.Errorf("the parent's row keeps %d reactions", n)
	}
	told, err := st.UnseenReactions(ctx, child.GetId(), "user")
	if err != nil || len(told) != 1 || told[0].GetMessage() != carried.GetId() {
		t.Fatalf("the reactions told are %v, %v, want the one on row %d", told, err, carried.GetId())
	}
	if again, err := st.UnseenReactions(ctx, child.GetId(), "user"); err != nil || len(again) != 0 {
		t.Errorf("the reactions told a second time are %v, %v", again, err)
	}
}

// A write tried again starts from the messages as the caller gave them: an id a rolled back attempt stamped never makes the compaction
// take the summary for a stored message (defect 7.18)
func TestCompactTriedAgainStartsFromTheGivenMessages(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, _, _ := compressionStore(t, "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "one"})
	stored, err := st.Messages(ctx, id, sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	list := []*sessionsv1.Message{compressionSummary("sum")}
	given := asGiven(list)
	failed := errors.New("the attempt failed")
	revision := compressionRevision(t, st, id)
	if err := st.write(ctx, func(tx *sql.Tx) error {
		if err := st.compactTx(ctx, tx, compaction{session: id, through: stored[0].GetId(), revision: &revision, messages: list}); err != nil {
			return err
		}
		return failed
	}); !errors.Is(err, failed) {
		t.Fatal(err)
	}
	if list[0].GetId() == 0 || list[0].GetUid() == "" || list[0].GetTime() == nil {
		t.Fatal("the rolled back attempt stamped nothing on the message")
	}
	given()
	if list[0].GetId() != 0 || list[0].GetUid() != "" || list[0].GetTime() != nil || list[0].GetCompacted() {
		t.Fatalf("the message was not put back as given: %v", list[0])
	}
	if err := st.Compact(ctx, id, stored[0].GetId(), revision, list, nil, nil); err != nil {
		t.Fatal(err)
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil || len(model) != 1 || model[0].GetText() != "sum" || model[0].GetId() != list[0].GetId() {
		t.Fatalf("after the compaction the model reads %v: %v", model, err)
	}
	// A message given with stamps gets them back, and the uids absorbed are a copy of their own
	at := timestamppb.New(time.Unix(100, 0))
	m := &sessionsv1.Message{Id: 7, Uid: "u", Time: at, Absorbed: []string{"a"}, Removed: true}
	given = asGiven([]*sessionsv1.Message{m})
	m.Id, m.Uid, m.Time, m.Removed = 9, "v", nil, false
	m.Absorbed[0] = "changed"
	given()
	if m.GetId() != 7 || m.GetUid() != "u" || m.GetTime() != at || !m.GetRemoved() || !slices.Equal(m.GetAbsorbed(), []string{"a"}) {
		t.Fatalf("the message was not put back as given: %v", m)
	}
}

// Tip walks continuations forward from any segment and Lineage returns the chain that holds the session; a continuation whose parent did
// not end for compression is no step, a branch starts its own lineage, and a second continuation of one parent reads alone
// (upstream test_lineage.py tip and lineage rules)
func TestTipAndLineageWalkContinuations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, root, exec, _ := compressionStore(t, "")
	middle, err := st.Continue(ctx, root, compressionRevision(t, st, root), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("1")})
	if err != nil {
		t.Fatal(err)
	}
	tip, err := st.Continue(ctx, middle.GetId(), compressionRevision(t, st, middle.GetId()), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("2")})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{root, middle.GetId(), tip.GetId()}
	for _, id := range want {
		if got, err := st.Tip(ctx, id); err != nil || got != tip.GetId() {
			t.Fatalf("Tip(%s) = %q, %v", id, got, err)
		}
		if got, err := st.Lineage(ctx, id); err != nil || !slices.Equal(got, want) {
			t.Fatalf("Lineage(%s) = %v, %v", id, got, err)
		}
	}
	if got, err := st.Tip(ctx, "missing"); err != nil || got != "missing" {
		t.Fatalf("Tip of a session the store does not have = %q, %v", got, err)
	}
	if got, err := st.Lineage(ctx, "missing"); err != nil || len(got) != 0 {
		t.Fatalf("Lineage of a session the store does not have = %v, %v", got, err)
	}
	// A second continuation of the root, ended for another reason, is off the chain the walk takes
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, ended_at, end_reason)
		VALUES ('stray', 'default', 'app', ?, ?, ?, 9e9, 9e9, ?)`, sessions.RelationContinuation, root, root, sessions.EndNewSession)
	if got, err := st.Tip(ctx, root); err != nil || got != tip.GetId() {
		t.Fatalf("Tip(root) with a stray sibling = %q, %v", got, err)
	}
	if got, err := st.Lineage(ctx, "stray"); err != nil || !slices.Equal(got, []string{"stray"}) {
		t.Fatalf("Lineage of a stray sibling = %v, %v", got, err)
	}
	branch, err := st.Branch(ctx, &sessionsv1.BranchRequest{Id: tip.GetId(), Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.Lineage(ctx, branch.GetId()); err != nil || !slices.Equal(got, []string{branch.GetId()}) {
		t.Fatalf("Lineage of a branch = %v, %v", got, err)
	}
	// A continuation row under a parent that did not end for compression is no step
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES ('early', 'default', 'app', ?, ?,
		?, 1)`, sessions.RelationContinuation, branch.GetId(), branch.GetId())
	if got, err := st.Tip(ctx, branch.GetId()); err != nil || got != branch.GetId() {
		t.Fatalf("Tip of a parent that did not end for compression = %q, %v", got, err)
	}
	var walked []string
	err = st.write(ctx, func(tx *sql.Tx) error {
		var err error
		walked, err = chainFrom(ctx, tx, middle.GetId())
		return err
	})
	if err != nil || !slices.Equal(walked, want[1:]) {
		t.Fatalf("the chain from the middle = %v, %v", walked, err)
	}
}

// ReopenOrphan clears the compression end of a session no continuation follows and no live summary lock holds; an expired lock and a
// lock of an ended process are deleted with it (upstream reopen_orphaned_compression_session)
func TestReopenOrphan(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, exec, row := compressionStore(t, "")
	reopen := func(want bool) {
		t.Helper()
		if got, err := st.ReopenOrphan(ctx, id); err != nil || got != want {
			t.Fatalf("ReopenOrphan = %v, %v, want %v", got, err, want)
		}
	}
	for _, missing := range []string{"", "missing"} {
		if got, err := st.ReopenOrphan(ctx, missing); err != nil || got {
			t.Fatalf("ReopenOrphan(%q) = %v, %v", missing, got, err)
		}
	}
	reopen(false)
	closeIt := func() {
		exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndCompression, id)
	}
	closeIt()
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, ?, 1, 9e9)`, id, st.self()+":turn")
	reopen(false)
	exec(`UPDATE compression_locks SET expires_at = 2 WHERE session_id = ?`, id)
	reopen(true)
	var locks int
	var reason sql.NullString
	if err := row(`SELECT (SELECT COUNT(*) FROM compression_locks), end_reason FROM sessions WHERE id = ?`, id).Scan(&locks, &reason); err != nil ||
		locks != 0 || reason.Valid {
		t.Fatalf("after the reopen there are %d locks and the end %v: %v", locks, reason, err)
	}
	// A lock whose holder names an ended process holds nothing, and a holder that names no process waits for its lock to expire
	closeIt()
	exec(`INSERT INTO compression_locks (session_id, holder, acquired_at, expires_at) VALUES (?, 'no process', 1, 9e9)`, id)
	reopen(false)
	ended, err := running.Join(st.config.Dir(), running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	gone := ended.Key()
	if err := ended.Close(); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE compression_locks SET holder = ? WHERE session_id = ?`, gone+":turn", id)
	reopen(true)
	// A continuation keeps its parent closed
	closeIt()
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES ('next', 'default', 'app', ?, ?,
		?, 1)`, sessions.RelationContinuation, id, id)
	reopen(false)
}

// The durable counters read as zero for what is missing or unreadable, store values clamped at zero, count an overload in one statement
// and arm and disarm the recovery clock (upstream compression counters and their getters)
func TestCompressionCounters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, exec, _ := compressionStore(t, "")
	if got, err := st.Counters(ctx, "missing"); err != nil || got != (sessions.Counters{}) {
		t.Fatalf("Counters of a session the store does not have = %v, %v", got, err)
	}
	for counter, value := range map[sessions.Counter]int{sessions.CounterFallback: 2, sessions.CounterIneffective: -3, sessions.CounterOverload: 5} {
		if err := st.SetCounter(ctx, id, counter, value); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Unix(2000000000, 0)
	if err := st.SetRecovery(ctx, id, deadline); err != nil {
		t.Fatal(err)
	}
	got, err := st.Counters(ctx, id)
	if err != nil || got.Fallback != 2 || got.Ineffective != 0 || got.Overload != 5 || !got.Recovery.Equal(deadline) {
		t.Fatalf("Counters = %v, %v", got, err)
	}
	if n, ok, err := st.Overloaded(ctx, id); err != nil || !ok || n != 6 {
		t.Fatalf("Overloaded = %d, %v, %v", n, ok, err)
	}
	for _, missing := range []string{"", "missing"} {
		if n, ok, err := st.Overloaded(ctx, missing); err != nil || ok || n != 0 {
			t.Fatalf("Overloaded(%q) = %d, %v, %v", missing, n, ok, err)
		}
		if err := st.SetCounter(ctx, missing, sessions.CounterFallback, 1); err != nil {
			t.Fatal(err)
		}
	}
	for _, disarm := range []time.Time{{}, time.Unix(-5, 0)} {
		if err := st.SetRecovery(ctx, id, disarm); err != nil {
			t.Fatal(err)
		}
		if got, err := st.Counters(ctx, id); err != nil || !got.Recovery.IsZero() {
			t.Fatalf("a disarmed clock reads %v, %v", got.Recovery, err)
		}
	}
	if err := st.SetCounter(ctx, id, 0, 1); err == nil {
		t.Fatal("a counter that is none of the constants was stored")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Fatalf("a counter that is none of the constants was refused with %v", err)
	}
	exec(`UPDATE sessions SET compression_fallback_streak = 'many', compression_overload_streak = -4, compression_recovery_deadline = 'soon' WHERE id = ?`, id)
	if got, err := st.Counters(ctx, id); err != nil || got.Fallback != 0 || got.Overload != 0 || !got.Recovery.IsZero() {
		t.Fatalf("unreadable counters read %v, %v", got, err)
	}
	if n, ok, err := st.Overloaded(ctx, id); err != nil || !ok || n != 1 {
		t.Fatalf("an overload over a negative count = %d, %v, %v", n, ok, err)
	}
	// Two processes that count at once both count
	done := make(chan error, 2)
	for range 2 {
		go func() {
			_, _, err := st.Overloaded(ctx, id)
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if got, err := st.Counters(ctx, id); err != nil || got.Overload != 3 {
		t.Fatalf("after two more overloads the count is %d, %v", got.Overload, err)
	}
}
