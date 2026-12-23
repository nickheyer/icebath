package sessions

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// chatSession creates a session under profile and session key with optional ended state.
func chatSession(t *testing.T, st *store, profile, key string, started float64, ended bool) string {
	t.Helper()
	id := authoritySession(t, st)
	fencedExec(t, st, `UPDATE sessions SET profile = ?, session_key = NULLIF(?, ''), started_at = ?,
		ended_at = CASE WHEN ? THEN ? ELSE NULL END WHERE id = ?`, profile, key, started, ended, started+1, id)
	return id
}

// chatRoute inserts a gateway_routing entry pointing key at session in scope.
func chatRoute(t *testing.T, st *store, scope, key, session string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES (?, ?, json_object('session_id', ?,
		'platform', 'acme'), 1)`, scope, key, session)
}

// chatRouted returns the session_id referenced by gateway_routing for scope and key.
func chatRouted(t *testing.T, st *store, scope, key string) string {
	t.Helper()
	return fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE scope = ? AND session_key = ?`, scope, key)
}

// queuedIn returns queued admission IDs for session in queue order.
func queuedIn(t *testing.T, l authority.Admissions, session string) []string {
	t.Helper()
	rows, err := l.List(t.Context(), session, true)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	return ids
}

// CarryQueued transfers only matching queued admissions in sequence order along with matching routes across scopes,
// preserving lineage and idempotent retry lookup on the successor.
func TestCarryQueuedMovesOnlyTheNamedQueuedInputsAndTheChatsRoute(t *testing.T) {
	t.Parallel()
	st, l, epoch, _ := admOpen(t)
	ctx := t.Context()
	from := chatSession(t, st, "default", "chat-w4", 100, false)
	to := chatSession(t, st, "default", "chat-w4", 200, false)
	stranger := chatSession(t, st, "default", "chat-other", 150, false)
	done := admAdmit(t, l, admInput(epoch, from, "done", "answered already"), true)
	x := admAdmit(t, l, admInput(epoch, from, "x", "first"), true)
	y := admAdmit(t, l, admInput(epoch, from, "y", "second"), true)
	held := admAdmit(t, l, admInput(epoch, from, "held", "third"), true)
	left := admAdmit(t, l, admInput(epoch, from, "left", "not named"), true)
	admSettle(t, l, admClaim(t, l, epoch, from, done.ID))
	admAdmit(t, l, admInput(epoch, to, "held", "third"), true)
	chatRoute(t, st, "", "chat-w4", from)
	chatRoute(t, st, "thread", "chat-w4", from)
	chatRoute(t, st, "", "chat-other", stranger)
	revision := func(id string) int64 {
		return admNumber(t, st, `SELECT runtime_revision FROM sessions WHERE id = ?`, id)
	}
	before := map[string]int64{from: revision(from), to: revision(to)}

	moved, err := l.CarryQueued(ctx, epoch, from, to, []string{y.ID, done.ID, held.ID, x.ID, "adm-missing"})
	if err != nil || !slices.Equal(moved, []string{x.ID, y.ID}) {
		t.Fatalf("CarryQueued() = %v, %v, want %v in queue order", moved, err, []string{x.ID, y.ID})
	}
	if got := queuedIn(t, l, from); !slices.Equal(got, []string{held.ID, left.ID}) {
		t.Fatalf("source queued IDs = %v", got)
	}
	for _, want := range []authority.Admission{x, y} {
		got, err := l.Get(ctx, want.ID)
		if err != nil || got == nil || got.Session != to || got.Request != want.Request || got.Seq != want.Seq || got.Status != authority.AdmissionQueued {
			t.Fatalf("carried admission %s = %+v, %v", want.ID, got, err)
		}
		if lineage := fencedText(t, st, `SELECT lineage_json FROM admissions WHERE admission_id = ?`, want.ID); lineage != `["`+to+`"]` {
			t.Fatalf("carried admission %s lineage = %s", want.ID, lineage)
		}
	}
	if replay := admAdmit(t, l, admInput(epoch, to, "x", "first"), false); replay.ID != x.ID {
		t.Fatalf("carried replay = %+v", replay)
	}
	if status := admStatus(t, st, done.ID); status != "terminal:completed" {
		t.Fatalf("settled admission status = %s", status)
	}
	for _, scope := range []string{"", "thread"} {
		if got := chatRouted(t, st, scope, "chat-w4"); got != to {
			t.Fatalf("route in scope %q = %s, want %s", scope, got, to)
		}
	}
	if platform := fencedText(t, st, `SELECT json_extract(entry_json, '$.platform') FROM gateway_routing WHERE scope = '' AND session_key = 'chat-w4'`); platform != "acme" {
		t.Fatalf("moved route platform = %q, want acme", platform)
	}
	if got := chatRouted(t, st, "", "chat-other"); got != stranger {
		t.Fatalf("unrelated route = %s, want %s", got, stranger)
	}
	for _, id := range []string{from, to} {
		if got := revision(id); got != before[id]+1 {
			t.Fatalf("session %s revision = %d, want %d", id, got, before[id]+1)
		}
	}

	again, err := l.CarryQueued(ctx, epoch, from, to, []string{x.ID, y.ID, held.ID})
	if err != nil || len(again) != 0 {
		t.Fatalf("second CarryQueued moved %v, %v", again, err)
	}
	if got := queuedIn(t, l, to); !slices.Contains(got, x.ID) || !slices.Contains(got, y.ID) {
		t.Fatalf("target queued IDs after repeat = %v", got)
	}
	if got := queuedIn(t, l, from); !slices.Equal(got, []string{held.ID, left.ID}) {
		t.Fatalf("source queued IDs after repeat = %v", got)
	}
}

// CarryQueued rejects non-successor targets with admission_conflict and missing sessions with not_found, modifying nothing.
func TestCarryQueuedRefusesATargetThatDoesNotSucceedTheSession(t *testing.T) {
	t.Parallel()
	st, l, epoch, _ := admOpen(t)
	ctx := t.Context()
	for _, c := range []struct {
		name            string
		fromKey, toKey  string
		profile         string
		started         float64
		ended, sameAsIt bool
	}{
		{name: "different chat", fromKey: "chat-a", toKey: "chat-b", profile: "default", started: 200},
		{name: "different profile", fromKey: "chat-c", toKey: "chat-c", profile: "acme-other", started: 200},
		{name: "earlier session", fromKey: "chat-d", toKey: "chat-d", profile: "default", started: 50},
		{name: "ended session", fromKey: "chat-e", toKey: "chat-e", profile: "default", started: 200, ended: true},
		{name: "missing session key", fromKey: "", toKey: "", profile: "default", started: 200},
		{name: "same session", fromKey: "chat-f", toKey: "chat-f", profile: "default", started: 200, sameAsIt: true},
	} {
		from := chatSession(t, st, "default", c.fromKey, 100, false)
		to := from
		if !c.sameAsIt {
			to = chatSession(t, st, c.profile, c.toKey, c.started, c.ended)
		}
		x := admAdmit(t, l, admInput(epoch, from, "x-"+c.fromKey+"-"+c.toKey, "waits"), true)
		key := c.fromKey
		if key != "" {
			chatRoute(t, st, "", key, from)
		}
		moved, err := l.CarryQueued(ctx, epoch, from, to, []string{x.ID})
		refusedWith(t, err, fault.ReasonAdmissionConflict, "carry to "+c.name)
		if len(moved) != 0 || !slices.Equal(queuedIn(t, l, from), []string{x.ID}) {
			t.Fatalf("carry to %s moved %v", c.name, moved)
		}
		if key != "" && chatRouted(t, st, "", key) != from {
			t.Fatalf("carry to %s unexpectedly moved route", c.name)
		}
	}
	from := chatSession(t, st, "default", "chat-g", 100, false)
	x := admAdmit(t, l, admInput(epoch, from, "x-missing", "waits"), true)
	_, err := l.CarryQueued(ctx, epoch, from, "missing-session", []string{x.ID})
	refusedWith(t, err, fault.ReasonNotFound, "carry to missing target")
	_, err = l.CarryQueued(ctx, epoch, "missing-session", from, []string{x.ID})
	refusedWith(t, err, fault.ReasonNotFound, "carry from missing source")
}

// Queued admissions behind an unknown-outcome turn stay on from while chat routes still advance to to.
func TestCarryQueuedMovesNothingBehindAnUnknownInput(t *testing.T) {
	t.Parallel()
	st, l, epoch, _ := admOpen(t)
	ctx := t.Context()
	from := chatSession(t, st, "default", "chat-w4", 100, false)
	to := chatSession(t, st, "default", "chat-w4", 200, false)
	ledgerInsert(t, st, "lost-turn", from, "[]", "unknown", "", int64(epoch), 1)
	x := admAdmit(t, l, admInput(epoch, from, "x", "waits"), true)
	chatRoute(t, st, "", "chat-w4", from)
	moved, err := l.CarryQueued(ctx, epoch, from, to, []string{x.ID})
	if err != nil || len(moved) != 0 {
		t.Fatalf("carry behind unknown turn moved %v, %v", moved, err)
	}
	if got, err := l.Get(ctx, x.ID); err != nil || got == nil || got.Session != from {
		t.Fatalf("admission behind unknown turn = %+v, %v", got, err)
	}
	if got := chatRouted(t, st, "", "chat-w4"); got != to {
		t.Fatalf("chat route = %s, want %s", got, to)
	}
}
