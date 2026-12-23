package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// compressionStore creates an owned test session with config and messages, returning the store, session ID, exec helper, and queryRow helper.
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

// compressionRevision returns the current transcript_revision for id.
func compressionRevision(t *testing.T, st *store, id string) int64 {
	t.Helper()
	_, _, revision, err := st.TranscriptMark(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

// compressionSummary returns a summary message for compaction or continuation tests.
func compressionSummary(text string) *sessionsv1.Message {
	return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text, Summary: true}
}

// Continue atomically closes the parent for compression, migrates settings, goal, title, notes, and messages
// to the continuation session, and clears parent ownership (upstream publish_compression_child).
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
		t.Fatalf("continuation = %v", child)
	}
	var reason, owner, project, profile, mode, title string
	var compressions int
	if err := row(`SELECT p.end_reason, p.owner, c.project_id, c.transport_profile, c.billing_mode, COALESCE(p.title, ''), c.compressions
		FROM sessions p JOIN sessions c ON c.parent_session_id = p.id WHERE p.id = ?`, parent).Scan(&reason, &owner, &project, &profile, &mode, &title,
		&compressions); err != nil {
		t.Fatal(err)
	}
	if reason != sessions.EndCompression || owner != "" || project != "p1" || profile != "tp" || mode != "plan" || title != "" || compressions != 1 {
		t.Fatalf("parent end=%q owner=%q title=%q; child project=%q transport=%q mode=%q compressions=%d", reason, owner, title, project, profile,
			mode, compressions)
	}
	var notes, active int
	if err := row(`SELECT (SELECT COUNT(*) FROM session_notes WHERE session_id = ?1), (SELECT COUNT(*) FROM messages WHERE session_id = ?1 AND active = 1)`,
		child.GetId()).Scan(&notes, &active); err != nil {
		t.Fatal(err)
	}
	if notes != 1 || active != 1 || child.GetMessages() != 1 {
		t.Fatalf("continuation notes=%d active=%d count=%d", notes, active, child.GetMessages())
	}
	// Active standing goal transfers atomically from parent to continuation (defect 7.4).
	var held map[string]json.RawMessage
	if err := json.Unmarshal([]byte(child.GetModelConfig()), &held); err != nil || !standingGoal(held[goalKey]) || held["_settings"] == nil {
		t.Fatalf("continuation model_config = %s", child.GetModelConfig())
	}
	left, err := st.Get(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	var kept map[string]json.RawMessage
	if err := json.Unmarshal([]byte(left.GetModelConfig()), &kept); err != nil || kept[goalKey] != nil || kept["_settings"] == nil {
		t.Fatalf("parent retained goal in model_config = %s", left.GetModelConfig())
	}
}

// Cleared goals and child-overridden goals remain untouched across Continue (upstream _migrate_worker_automation).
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
		t.Fatalf("cleared goal modified: parent=%s continuation=%s", left.GetModelConfig(), child.GetModelConfig())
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
		t.Fatalf("overridden goal: parent=%s continuation=%s", left.GetModelConfig(), child.GetModelConfig())
	}
	if _, err := st.Continue(ctx, parent, 0, &sessionsv1.Session{ModelConfig: "[]"}, []*sessionsv1.Message{compressionSummary("s")}); err == nil {
		t.Fatal("non-object model_config succeeded")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Fatalf("non-object model_config refused with %v", err)
	}
}

// Continue rejects empty handoffs, explicitly ended parents, duplicate child IDs, and already-continued parents,
// while allowing import-ended parents (upstream test_compression_lineage_guard.py).
func TestContinueRefusals(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, parent, exec, _ := compressionStore(t, "")
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, nil); !errors.Is(err, fault.ErrCompressionPublishRefused) {
		t.Fatalf("empty handoff returned %v", err)
	}
	exec(`UPDATE sessions SET ended_at = 1, end_reason = ? WHERE id = ?`, sessions.EndReset, parent)
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")}); !errors.Is(err,
		fault.ErrCompressionPublishRefused) {
		t.Fatalf("reset-ended parent returned %v", err)
	}
	exec(`UPDATE sessions SET end_reason = ? WHERE id = ?`, sessions.EndImported, parent)
	other, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{Id: other.GetId()}, []*sessionsv1.Message{compressionSummary("s")}); !errors.Is(
		err, fault.ErrConflict) {
		t.Fatalf("colliding child ID returned %v", err)
	}
	child, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")})
	if err != nil {
		t.Fatalf("Continue on import-ended parent failed: %v", err)
	}
	if child.GetParentId() != parent {
		t.Fatalf("child parent = %q, want %q", child.GetParentId(), parent)
	}
	if err := st.Own(ctx, parent); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Continue(ctx, parent, compressionRevision(t, st, parent), &sessionsv1.Session{}, []*sessionsv1.Message{compressionSummary("s")}); !errors.Is(err,
		sessions.ErrStale) {
		t.Fatalf("second Continue returned %v", err)
	}
}

// Model-only messages carried into a continuation also clone the user-visible parent row as compacted with display_slot linked (design 3.31a).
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
		t.Fatalf("carried display row = %q active=%d compacted=%d slot=%v (copy=%d)", text, active, compacted, slot, carried.GetId())
	}
	shown, err := st.Messages(ctx, child.GetId(), sessions.Display)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shown, func(m *sessionsv1.Message) bool { return m.GetText() == "the long original" }) {
		t.Fatalf("display messages = %v, missing original text", shown)
	}
}

// Tail messages between watermark and ceiling are cloned into child with full metadata while leaving parent rows intact,
// and lease verification/renewal is enforced first.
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
		t.Fatalf("expired lease returned %v", err)
	}
	child, err := publish(true)
	if err != nil {
		t.Fatalf("refreshed lease failed: %v", err)
	}
	var count, observed int
	var metadata, text string
	if err := row(`SELECT COUNT(*), MAX(observed), MAX(COALESCE(display_metadata, '')), GROUP_CONCAT(content, '|' ORDER BY id) FROM messages
		WHERE session_id = ? AND active = 1`, child).Scan(&count, &observed, &metadata, &text); err != nil {
		t.Fatal(err)
	}
	if count != 2 || observed != 1 || metadata != `{"error_surface":"x"}` || text != "s|late" {
		t.Fatalf("child rows=%d text=%q observed=%d metadata=%q", count, text, observed, metadata)
	}
	var left int
	if err := row(`SELECT COUNT(*) FROM messages WHERE session_id = ? AND active = 1`, parent).Scan(&left); err != nil || left != 3 {
		t.Fatalf("parent active rows = %d: %v", left, err)
	}
}

// Leased publications fail with ErrCompressionBusy before checking parent existence or empty handoffs
// (upstream test_publication_checks_lease_before_missing_parent_and_handoff).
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
			t.Errorf("unheld lease (%d messages) returned %v, want ErrCompressionBusy", len(list), err)
		}
		if got, err := st.Get(ctx, "child"); err == nil && got != nil {
			t.Errorf("refused publication created child %v", got)
		}
	}
}

// Continue rejects missing or empty parent IDs with ErrCompressionPublishRefused before inspecting messages and writes nothing
// (upstream test_publish_unknown_parent_is_refused and test_publish_input_shape_refusals_touch_nothing).
func TestContinueRefusesAParentTheStoreDoesNotHave(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, _ := openTestStore(t, t.TempDir())
	for _, parent := range []string{"missing", ""} {
		for _, list := range [][]*sessionsv1.Message{nil, {compressionSummary("s")}} {
			if _, err := st.Continue(ctx, parent, 0, &sessionsv1.Session{Id: "child"}, list); !errors.Is(err, fault.ErrCompressionPublishRefused) {
				t.Errorf("Continue(%q, %d msgs) = %v, want ErrCompressionPublishRefused", parent, len(list), err)
			}
			if _, err := st.Get(ctx, "child"); !errors.Is(err, sessions.ErrNotFound) {
				t.Errorf("refused Continue(%q) created child: %v", parent, err)
			}
		}
	}
}

// Under concurrent continueTx calls sharing a lock holder, only the lock holder commits and the rival fails with ErrCompressionBusy
// (upstream test_two_fenced_publishers_only_the_lease_holder_lands).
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
		t.Fatalf("race results = (%v, %v), want (nil, ErrCompressionBusy)", errs[0], errs[1])
	}
	if tip, err := st.Tip(ctx, parent); err != nil || tip != "from-a" {
		t.Fatalf("Tip(%s) = %q, %v, want from-a", parent, tip, err)
	}
	if _, err := st.Get(ctx, "from-b"); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("losing publication persisted from-b: %v", err)
	}
}

// Continuation directory, surface, and profile default to parent values when unset (upstream test_publish_child_cwd_falls_back_to_the_parent).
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
			t.Fatalf("given %v: continuation dir=%q surface=%q profile=%q", given, child.GetDirectory(), child.GetSurface(),
				child.GetProfile())
		}
	}
}

// Continue clears auto_archived state while preserving manual archives.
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
			t.Fatalf("swept=%v: child archived=%v (auto=%v), parent archived=%v", swept, child.GetArchived(), child.GetAutoArchived(),
				left.GetArchived())
		}
	}
}

// Continue advances local session receipts and gateway routes to the continuation session without modifying unrelated sessions
// (upstream advance_local_target).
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
		t.Fatalf("receipt = %+v (%v), want target %s", receipt, err, child.GetId())
	}
	if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != child.GetId() {
		t.Fatalf("ValidateLineage = %q, %v", tip, err)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = ?`, binding.Route); got !=
		child.GetId() {
		t.Fatalf("route target = %q, want %s", got, child.GetId())
	}
	receipts := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`)
	if _, err := st.Continue(ctx, other, compressionRevision(t, st, other), &sessionsv1.Session{},
		[]*sessionsv1.Message{compressionSummary("so far")}); err != nil {
		t.Fatalf("Continue on non-receipted session failed: %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM session_receipts`); n != receipts {
		t.Fatalf("non-receipted Continue changed receipt count from %d to %d", receipts, n)
	}
}

// Continue rehomes queued admissions (preserving IDs, request IDs, seq, and replayability) unless an unknown-outcome
// turn blocks the queue or publication.rehome is false (upstream rehome_queued_inputs,
// test_rotation_preserves_admission_identity_and_lost_ack_fifo).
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
		t.Fatalf("continuation queue = %+v, %v, want [%s %s]", moved, err, next.ID, later.ID)
	}
	if left, err := l.List(ctx, parent, true); err != nil || len(left) != 1 || left[0].ID != turn.ID || left[0].Status != authority.AdmissionStarted {
		t.Fatalf("parent active list = %+v, %v, want started %s", left, err, turn.ID)
	}
	for _, id := range []string{next.ID, later.ID} {
		if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = ?`, id); lineage != `["`+child.GetId()+`"]` {
			t.Fatalf("moved admission %s lineage = %s", id, lineage)
		}
	}
	if replay := admAdmit(t, l, admInput(epoch, child.GetId(), "next", "second"), false); replay.ID != next.ID {
		t.Fatalf("moved admission replay = %+v", replay)
	}
	if revision := admNumber(t, st, revisionOf, parent); revision != before+1 {
		t.Fatalf("parent revision = %d, want %d", revision, before+1)
	}
	if revision := admNumber(t, st, revisionOf, child.GetId()); revision != 1 {
		t.Fatalf("child revision = %d, want 1", revision)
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
		t.Fatalf("Continue with unknown-blocked queue failed: %v", err)
	}
	if left, err := l.List(ctx, parent, true); err != nil || len(left) != 2 || left[0].ID != cut.ID || left[1].ID != waiting.ID {
		t.Fatalf("parent queue = %+v, %v, want unknown + queued", left, err)
	}
	if moved, err := l.List(ctx, child.GetId(), true); err != nil || len(moved) != 0 {
		t.Fatalf("queue moved past unknown admission: %+v, %v", moved, err)
	}
	if revision := admNumber(t, st, revisionOf, parent); revision != before {
		t.Fatalf("parent revision changed to %d with no move, want %d", revision, before)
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
		t.Fatalf("non-rehoming Continue left parent=%+v, %v", left, err)
	}
	if moved, err := l.List(ctx, continuation, true); err != nil || len(moved) != 0 {
		t.Fatalf("non-rehoming Continue moved=%+v, %v", moved, err)
	}
}

// Concurrent post-watermark messages are cloned with full metadata and display_slot while originals are marked removed (defect 7.17).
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
		t.Fatalf("cloned row: observed=%d metadata=%q admission=%q slot=%v", observed, metadata, admission, slot)
	}
	var removed int
	if err := row(`SELECT COUNT(*) FROM messages WHERE id = ? AND active = 0 AND compacted = 0`, stored[1].GetId()).Scan(&removed); err != nil || removed != 1 {
		t.Fatalf("original row not marked removed: %v", err)
	}
}

// reactedRow finds the unique message in list matching text.
func reactedRow(t *testing.T, list []*sessionsv1.Message, text string) *sessionsv1.Message {
	t.Helper()
	var found []*sessionsv1.Message
	for _, m := range list {
		if m.GetText() == text {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected 1 row with %q, found %d: %v", text, len(found), list)
	}
	return found[0]
}

// reactionsOn returns the reaction count on a message row.
func reactionsOn(t *testing.T, row func(string, ...any) *sql.Row, message int64) int {
	t.Helper()
	var n int
	if err := row(`SELECT COUNT(*) FROM message_reactions WHERE message_id = ?`, message).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// Cloned post-watermark messages and carried tail messages inherit reactions from their superseded originals
// (upstream test_row_snapshot_contract.py).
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
		t.Fatalf("cloned row %d reactions = %v", moved.GetId(), moved.GetReactions())
	}
	if n := reactionsOn(t, row, stored[1].GetId()); n != 0 {
		t.Errorf("removed original retained %d reactions", n)
	}
	told, err := st.UnseenReactions(ctx, id, "user")
	if err != nil || len(told) != 1 || told[0].GetMessage() != moved.GetId() {
		t.Fatalf("UnseenReactions = %v, %v, want row %d", told, err, moved.GetId())
	}
	if again, err := st.UnseenReactions(ctx, id, "user"); err != nil || len(again) != 0 {
		t.Errorf("UnseenReactions repeated = %v, %v", again, err)
	}
	// Carrying moved row in tail supersedes it and moves reactions to the tail replacement.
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
		t.Fatalf("tail row %d shown as %d with reactions %v", kept.GetId(), carried.GetId(), carried.GetReactions())
	}
}

// Continue transfers reactions from carried parent rows onto the continuation's copies (upstream test_row_snapshot_contract.py).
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
		t.Fatalf("continuation row %d reactions = %v, want row %d", copied.GetId(), copied.GetReactions(),
			carried.GetId())
	}
	if n := reactionsOn(t, row, stored[1].GetId()); n != 0 {
		t.Errorf("parent row retained %d reactions", n)
	}
	told, err := st.UnseenReactions(ctx, child.GetId(), "user")
	if err != nil || len(told) != 1 || told[0].GetMessage() != carried.GetId() {
		t.Fatalf("UnseenReactions = %v, %v, want row %d", told, err, carried.GetId())
	}
	if again, err := st.UnseenReactions(ctx, child.GetId(), "user"); err != nil || len(again) != 0 {
		t.Errorf("UnseenReactions repeated = %v, %v", again, err)
	}
}

// asGiven restores original message IDs, UIDs, timestamps, and absorbed slices after a rolled-back transaction (defect 7.18).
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
	failed := errors.New("attempt failed")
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
		t.Fatal("rolled-back attempt did not mutate list stamps")
	}
	given()
	if list[0].GetId() != 0 || list[0].GetUid() != "" || list[0].GetTime() != nil || list[0].GetCompacted() {
		t.Fatalf("message not restored: %v", list[0])
	}
	if err := st.Compact(ctx, id, stored[0].GetId(), revision, list, nil, nil); err != nil {
		t.Fatal(err)
	}
	model, err := st.Messages(ctx, id, sessions.Model)
	if err != nil || len(model) != 1 || model[0].GetText() != "sum" || model[0].GetId() != list[0].GetId() {
		t.Fatalf("model messages after retry = %v: %v", model, err)
	}
	// Restore pre-existing message stamps and deep-copied Absorbed slices.
	at := timestamppb.New(time.Unix(100, 0))
	m := &sessionsv1.Message{Id: 7, Uid: "u", Time: at, Absorbed: []string{"a"}, Removed: true}
	given = asGiven([]*sessionsv1.Message{m})
	m.Id, m.Uid, m.Time, m.Removed = 9, "v", nil, false
	m.Absorbed[0] = "changed"
	given()
	if m.GetId() != 7 || m.GetUid() != "u" || m.GetTime() != at || !m.GetRemoved() || !slices.Equal(m.GetAbsorbed(), []string{"a"}) {
		t.Fatalf("message not restored to initial values: %v", m)
	}
}

// Tip and Lineage follow compression continuations across canonical chains, isolating branches and stray sibling continuations
// (upstream test_lineage.py).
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
		t.Fatalf("Tip(missing) = %q, %v", got, err)
	}
	if got, err := st.Lineage(ctx, "missing"); err != nil || len(got) != 0 {
		t.Fatalf("Lineage(missing) = %v, %v", got, err)
	}
	// A secondary continuation off root for a non-compression reason stays outside the canonical chain.
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at, ended_at, end_reason)
		VALUES ('stray', 'default', 'app', ?, ?, ?, 9e9, 9e9, ?)`, sessions.RelationContinuation, root, root, sessions.EndNewSession)
	if got, err := st.Tip(ctx, root); err != nil || got != tip.GetId() {
		t.Fatalf("Tip(root) with stray sibling = %q, %v", got, err)
	}
	if got, err := st.Lineage(ctx, "stray"); err != nil || !slices.Equal(got, []string{"stray"}) {
		t.Fatalf("Lineage(stray) = %v, %v", got, err)
	}
	branch, err := st.Branch(ctx, &sessionsv1.BranchRequest{Id: tip.GetId(), Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := st.Lineage(ctx, branch.GetId()); err != nil || !slices.Equal(got, []string{branch.GetId()}) {
		t.Fatalf("Lineage(branch) = %v, %v", got, err)
	}
	// Continuations under parents not ended for compression are ignored.
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES ('early', 'default', 'app', ?, ?,
		?, 1)`, sessions.RelationContinuation, branch.GetId(), branch.GetId())
	if got, err := st.Tip(ctx, branch.GetId()); err != nil || got != branch.GetId() {
		t.Fatalf("Tip(non-compressed parent) = %q, %v", got, err)
	}
	var walked []string
	err = st.write(ctx, func(tx *sql.Tx) error {
		var err error
		walked, err = chainFrom(ctx, tx, middle.GetId())
		return err
	})
	if err != nil || !slices.Equal(walked, want[1:]) {
		t.Fatalf("chainFrom(middle) = %v, %v", walked, err)
	}
}

// ReopenOrphan clears compression closure when no continuation exists and any compression lock is absent, expired, or dead
// (upstream reopen_orphaned_compression_session).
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
		t.Fatalf("post-reopen locks=%d end_reason=%v (%v)", locks, reason, err)
	}
	// Dead-process lock holders can be reopened immediately; non-process holders must wait for expiration.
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
	// Existing continuation prevents reopening.
	closeIt()
	exec(`INSERT INTO sessions (id, profile, source, relation, conversation_id, parent_session_id, started_at) VALUES ('next', 'default', 'app', ?, ?,
		?, 1)`, sessions.RelationContinuation, id, id)
	reopen(false)
}

// Compression counters clamp negative/malformed values to 0, increment overload streak atomically, and set/clear recovery deadlines
// (upstream compression counters and getters).
func TestCompressionCounters(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	st, id, exec, _ := compressionStore(t, "")
	if got, err := st.Counters(ctx, "missing"); err != nil || got != (sessions.Counters{}) {
		t.Fatalf("Counters(missing) = %v, %v", got, err)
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
			t.Fatalf("cleared deadline = %v, %v", got.Recovery, err)
		}
	}
	if err := st.SetCounter(ctx, id, 0, 1); err == nil {
		t.Fatal("invalid counter unexpectedly succeeded")
	} else if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams {
		t.Fatalf("invalid counter refused with %v", err)
	}
	exec(`UPDATE sessions SET compression_fallback_streak = 'many', compression_overload_streak = -4, compression_recovery_deadline = 'soon' WHERE id = ?`, id)
	if got, err := st.Counters(ctx, id); err != nil || got.Fallback != 0 || got.Overload != 0 || !got.Recovery.IsZero() {
		t.Fatalf("corrupt counters read as %v, %v", got, err)
	}
	if n, ok, err := st.Overloaded(ctx, id); err != nil || !ok || n != 1 {
		t.Fatalf("Overloaded after negative value = %d, %v, %v", n, ok, err)
	}
	// Concurrent Overloaded calls both increment atomically.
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
		t.Fatalf("concurrent Overloaded total = %d, %v", got.Overload, err)
	}
}
