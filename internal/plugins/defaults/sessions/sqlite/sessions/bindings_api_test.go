package sessions

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
)

// apiBindingFor returns a valid API binding for session on route, with a custom field in the routing entry.
func apiBindingFor(session, route string) authority.NewAPIBinding {
	entry := map[string]any{"session_id": session, "created_at": "2026-01-02T03:04:05+00:00", "updated_at": "2026-01-02T03:04:05+00:00",
		"platform": "api_server", "extra": map[string]any{"kept": true}}
	return authority.NewAPIBinding{Session: session, Route: route, Source: authority.APISource,
		Origin: map[string]any{"user_id": "client-1", "platform": "api_server"}, Entry: entry,
		Receipt: map[string]any{"profile_id": "default", "session_id": session, "route": route, "entry": entry},
		Started: time.Unix(1700000000, 0)}
}

// BindAPI creates the session row, route columns, routing entry, declared key, and receipt atomically;
// identical retries are no-ops, while mismatched storage sources or declared keys fail with permission_denied or admission_conflict.
func TestBindAPIPublishesAndKeepsItsReceipt(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	binding := apiBindingFor("api-s1", "agent:main:api:api-s1")
	binding.Declared = "conv-1"
	if err := facet.BindAPI(t.Context(), epoch, binding, nil, ""); err != nil {
		t.Fatalf("BindAPI: %v", err)
	}
	for query, want := range map[string]string{
		`SELECT surface FROM sessions WHERE id = ?`:                                                                  authority.APISource,
		`SELECT session_key FROM sessions WHERE id = ?`:                                                              "agent:main:api:api-s1",
		`SELECT chat_id FROM sessions WHERE id = ?`:                                                                  "api-s1",
		`SELECT user_id FROM sessions WHERE id = ?`:                                                                  "client-1",
		`SELECT chat_type FROM sessions WHERE id = ?`:                                                                "dm",
		`SELECT hidden FROM sessions WHERE id = ?`:                                                                   "0",
		`SELECT json_extract(entry_json, '$.extra.kept') FROM gateway_routing WHERE entry_json LIKE '%' || ? || '%'`: "1",
		`SELECT json_extract(receipt_json, '$.profile_id') FROM api_bindings WHERE session_id = ?`:                   "default",
	} {
		if got := fencedText(t, st, query, "api-s1"); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	// Verify started_at, origin_json, and gateway_routing entry match the binding values.
	origin, err := authority.StoredObject(binding.Origin)
	if err != nil {
		t.Fatal(err)
	}
	routed, err := authority.StoredObject(binding.Entry)
	if err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		`SELECT started_at = 1700000000 FROM sessions WHERE id = ?`:                                                "1",
		`SELECT origin_json FROM sessions WHERE id = ?`:                                                            origin,
		`SELECT entry_json FROM gateway_routing WHERE scope = '' AND json_extract(entry_json, '$.session_id') = ?`: routed,
	} {
		if got := fencedText(t, st, query, "api-s1"); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
	if held, found, err := facet.DeclaredSession(t.Context(), "conv-1"); err != nil || !found || held != "api-s1" {
		t.Fatalf("DeclaredSession = %q, %v, %v", held, found, err)
	}
	stored, err := facet.APIBinding(t.Context(), "api-s1")
	if err != nil || stored == nil || stored.Profile != "default" || stored.Session != "api-s1" || stored.Declared != "conv-1" ||
		stored.Source != authority.APISource || stored.Route != binding.Route || stored.Room != nil || stored.RoomGeneration != 0 {
		t.Fatalf("APIBinding = %+v, %v", stored, err)
	}
	if missing, err := facet.APIBinding(t.Context(), "api-none"); err != nil || missing != nil {
		t.Fatalf("unbound APIBinding = %+v, %v", missing, err)
	}
	if _, found, err := facet.DeclaredSession(t.Context(), "conv-none"); err != nil || found {
		t.Fatalf("unknown DeclaredSession = %v, %v", found, err)
	}
	kept := fencedText(t, st, `SELECT receipt_json FROM api_bindings WHERE session_id = ?`, "api-s1")
	again := apiBindingFor("api-s1", "agent:main:api:api-s1")
	again.Entry["platform"] = "changed"
	again.Receipt = map[string]any{"profile_id": "another", "session_id": "api-s1", "route": "another-route", "entry": map[string]any{}}
	if err := facet.BindAPI(t.Context(), epoch, again, nil, ""); err != nil {
		t.Fatalf("replayed BindAPI: %v", err)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.platform') FROM gateway_routing WHERE session_key = ?`, binding.Route); got != "api_server" {
		t.Fatalf("replay overwrote routing entry: %q", got)
	}
	if got := fencedText(t, st, `SELECT receipt_json FROM api_bindings WHERE session_id = ?`, "api-s1"); got != kept {
		t.Fatalf("replay overwrote receipt: %s, want %s", got, kept)
	}
	room := apiBindingFor("api-s1", "agent:main:api:api-s1")
	room.Source, room.Title = authority.RoomSource, "Room"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, room, nil, ""), fault.ReasonPermissionDenied, "mismatched storage source")
	other := apiBindingFor("api-s1", "agent:main:api:api-s1")
	other.Declared = "conv-2"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, other, nil, ""), fault.ReasonAdmissionConflict, "mismatched declared key")
	if _, found, err := facet.DeclaredSession(t.Context(), "conv-2"); err != nil || found {
		t.Fatalf("refused BindAPI registered declared key: %v, %v", found, err)
	}
}

// Validation and transaction guards run in contract order (validation, epoch, gate, retired check, chain fence,
// declared key, and existing session source) and write nothing on failure.
func TestBindAPIRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	empty := apiBindingFor("api-x", "")
	refusedWith(t, facet.BindAPI(ctx, epoch, empty, nil, ""), fault.ReasonInvalidParams, "empty route")
	unnamed := apiBindingFor("api-x", "route-x")
	delete(unnamed.Receipt, "profile_id")
	refusedWith(t, facet.BindAPI(ctx, epoch, unnamed, nil, ""), fault.ReasonInvalidParams, "receipt missing profile")
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-kept", "route-kept"), nil, ""); err != nil {
		t.Fatal(err)
	}
	staleEpoch(t, facet.BindAPI(ctx, epoch+100, apiBindingFor("api-kept", "route-kept"), nil, ""), "stale epoch before stored receipt check")
	gate := authority.GateRefusal{Reason: fault.ReasonQueueFull, Field: "session_id", Detail: "runtime draining"}.Gate()
	staleEpoch(t, facet.BindAPI(ctx, epoch+100, apiBindingFor("api-x", "route-x"), gate, ""), "stale epoch before gate")
	gated, _ := fault.Refused(facet.BindAPI(ctx, epoch, apiBindingFor("api-x", "route-x"), gate, ""))
	if gated == nil || gated.Reason != fault.ReasonQueueFull || gated.Field != "session_id" || gated.Detail != "runtime draining" {
		t.Fatalf("gate refusal = %+v, want queue_full on session_id", gated)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('api-gone', ?, 0)`, now())
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor("api-gone", "route-gone"), nil, ""), fault.ReasonNotFound, "retired session ID")
	root := "api-root"
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 1)`, root, now())
	third := authority.APIGeneration(root, 2)
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor(third, "route-third"), nil, root), fault.ReasonChainMoved,
		"expired intermediate marker")
	if got := fencedText(t, st, `SELECT expires FROM retired_sessions WHERE session_id = ?`, root); got != "1" {
		t.Fatalf("refused BindAPI pinned marker: expires = %s", got)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 1)`, authority.APIGeneration(root, 1), now())
	if err := facet.BindAPI(ctx, epoch, apiBindingFor(third, "route-third"), nil, root); err != nil {
		t.Fatalf("BindAPI with intact chain markers: %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id IN (?, ?) AND expires = 0`, root,
		authority.APIGeneration(root, 1)); n != 2 {
		t.Fatalf("pinned chain markers = %d, want 2", n)
	}
	taken := apiBindingFor("api-y", "route-y")
	taken.Declared = "conv-1"
	held := apiBindingFor("api-z", "route-z")
	held.Declared = "conv-1"
	if err := facet.BindAPI(ctx, epoch, held, nil, ""); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, facet.BindAPI(ctx, epoch, taken, nil, ""), fault.ReasonAdmissionConflict, "claimed declared key")
	if holder, found, err := facet.DeclaredSession(ctx, "conv-1"); err != nil || !found || holder != "api-z" {
		t.Fatalf("refused BindAPI reassigned declared key to %q, %v, %v", holder, found, err)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('api-tui', 'default', 'tui', 'tui', 1)`)
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor("api-tui", "route-tui"), nil, ""), fault.ReasonPermissionDenied,
		"existing row from another source")
	// Roll back declared key registration if a subsequent check rejects the existing row.
	native := apiBindingFor("api-tui", "route-tui")
	native.Declared = "conv-native"
	refusedWith(t, facet.BindAPI(ctx, epoch, native, nil, ""), fault.ReasonPermissionDenied, "existing row from another source with declared key")
	if _, found, err := facet.DeclaredSession(ctx, "conv-native"); err != nil || found {
		t.Fatalf("refused BindAPI leaked declared key registration: %v, %v", found, err)
	}
	for _, id := range []string{"api-x", "api-gone", "api-y"} {
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id); n != 0 {
			t.Fatalf("refused BindAPI wrote row %s", id)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM api_bindings WHERE session_id IN ('api-x', 'api-gone', 'api-y', 'api-tui')`); n != 0 {
		t.Fatalf("refused BindAPI wrote %d receipts", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key IN ('route-x', 'route-gone', 'route-y', 'route-tui')`); n != 0 {
		t.Fatalf("refused BindAPI wrote %d routes", n)
	}
}

// Room bindings hide their sessions and reject conflicting titles or duplicate titles in the same profile.
func TestBindAPIRoomOwnsItsTitle(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	room := apiBindingFor("room_one", "route-room")
	room.Source, room.Title = authority.RoomSource, "Planning room"
	if err := facet.BindAPI(t.Context(), epoch, room, nil, ""); err != nil {
		t.Fatal(err)
	}
	if hidden, title := fencedText(t, st, `SELECT hidden FROM sessions WHERE id = 'room_one'`),
		fencedText(t, st, `SELECT title FROM sessions WHERE id = 'room_one'`); hidden != "1" || title != "Planning room" {
		t.Fatalf("room row hidden=%s title=%q", hidden, title)
	}
	other := apiBindingFor("room_two", "route-room-two")
	other.Source, other.Title = authority.RoomSource, "Planning room"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, other, nil, ""), fault.ReasonAdmissionConflict, "duplicate room title")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, title, started_at) VALUES ('room_three', 'default', ?, ?, 'Old', 1)`,
		authority.RoomSource, authority.RoomSource)
	renamed := apiBindingFor("room_three", "route-room-three")
	renamed.Source, renamed.Title = authority.RoomSource, "New"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, renamed, nil, ""), fault.ReasonAdmissionConflict, "mismatched existing title")
}

// Existing sessions with another session_key adopt the new route only when matching caller/declared key,
// and routes held by unbound sessions are reclaimed while bound routes fail.
func TestBindAPIAdoptsTheKeyAndTakesTheRouteBack(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES ('api-keyed', 'default', ?, ?, 'old-key', 1)`,
		authority.APISource, authority.APISource)
	refusedWith(t, facet.BindAPI(t.Context(), epoch, apiBindingFor("api-keyed", "route-keyed"), nil, ""), fault.ReasonAdmissionConflict,
		"existing key without caller match")
	wrong := apiBindingFor("api-keyed", "route-keyed")
	wrong.Caller = "another-key"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, wrong, nil, ""), fault.ReasonAdmissionConflict, "wrong caller key")
	keyed := apiBindingFor("api-keyed", "route-keyed")
	keyed.Caller = "old-key"
	if err := facet.BindAPI(t.Context(), epoch, keyed, nil, ""); err != nil {
		t.Fatalf("BindAPI with matching key: %v", err)
	}
	if got := fencedText(t, st, `SELECT session_key FROM sessions WHERE id = 'api-keyed'`); got != "route-keyed" {
		t.Fatalf("adopted session_key = %q, want route-keyed", got)
	}
	if held, found, _ := facet.DeclaredSession(t.Context(), "old-key"); !found || held != "api-keyed" {
		t.Fatalf("adopted key mapped to %q, %v", held, found)
	}
	if stored, _ := facet.APIBinding(t.Context(), "api-keyed"); stored == nil || stored.Declared != "old-key" {
		t.Fatalf("receipt after adoption = %+v", stored)
	}
	fencedExec(t, st, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES ('', 'route-heal', '{"session_id":"heal-1"}', 1)`)
	if err := facet.BindAPI(t.Context(), epoch, apiBindingFor("api-healed", "route-heal"), nil, ""); err != nil {
		t.Fatalf("BindAPI reclaiming unbound route: %v", err)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = 'route-heal'`); got != "api-healed" {
		t.Fatalf("route session_id = %q, want api-healed", got)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = '{"session_id":"api-keyed"}' WHERE session_key = 'route-heal'`)
	fencedExec(t, st, `DELETE FROM api_bindings WHERE session_id = 'api-healed'`)
	refusedWith(t, facet.BindAPI(t.Context(), epoch, apiBindingFor("api-healed", "route-heal"), nil, ""), fault.ReasonAdmissionConflict,
		"route held by bound session")
}

// Room titles are scoped per profile so separate profiles can bind identical room titles while same-profile duplicates fail.
func TestBindAPIRoomTitleIsHeldWithinItsProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	member := func(session, profile string) authority.NewAPIBinding {
		binding := apiBindingFor(session, "route-"+session)
		binding.Source, binding.Title = authority.RoomSource, "Group: r"
		binding.Receipt["profile_id"], binding.Receipt["storage_source"] = profile, authority.RoomSource
		binding.Receipt["room_identity"] = []any{"home", "r", "member-" + profile, profile}
		return binding
	}
	for session, profile := range map[string]string{"room_work": "work", "room_play": "play"} {
		if err := facet.BindAPI(ctx, epoch, member(session, profile), nil, ""); err != nil {
			t.Fatalf("BindAPI(%s, %s): %v", session, profile, err)
		}
		if got := fencedText(t, st, `SELECT profile || ' ' || surface || ' ' || hidden || ' ' || title FROM sessions WHERE id = ?`,
			session); got != profile+" "+authority.RoomSource+" 1 Group: r" {
			t.Fatalf("room row %s = %q", session, got)
		}
		stored, err := facet.APIBinding(ctx, session)
		if err != nil || stored == nil || stored.Source != authority.RoomSource || stored.Room == nil ||
			*stored.Room != [4]string{"home", "r", "member-" + profile, profile} || stored.RoomGeneration != 0 {
			t.Fatalf("receipt %s = %+v, %v", session, stored, err)
		}
	}
	refusedWith(t, facet.BindAPI(ctx, epoch, member("room_work_two", "work"), nil, ""), fault.ReasonAdmissionConflict,
		"duplicate title in same profile")
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM sessions WHERE id = 'room_work_two') +
		(SELECT COUNT(*) FROM gateway_routing WHERE session_key = 'route-room_work_two') +
		(SELECT COUNT(*) FROM api_bindings WHERE session_id = 'room_work_two')`); n != 0 {
		t.Fatalf("refused room bind wrote %d rows", n)
	}
	// Existing rows check title uniqueness within their own row profile regardless of the receipt's profile.
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, title, started_at) VALUES ('room_moved', 'elsewhere', ?, ?, 'Group: r', 1)`,
		authority.RoomSource, authority.RoomSource)
	if err := facet.BindAPI(ctx, epoch, member("room_moved", "work"), nil, ""); err != nil {
		t.Fatalf("BindAPI for existing room row in separate profile: %v", err)
	}
}

// BindAPI evaluates gate inside the write transaction after epoch checks and before writes.
func TestBindAPIAsksTheGateInsideTheWrite(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	asked, open := 0, 0
	gate := authority.Gate(func() *authority.GateRefusal {
		asked++
		if asked <= open {
			return nil
		}
		return &authority.GateRefusal{Reason: "runtime_draining", Field: "owner", Detail: "drain started"}
	})
	drained, _ := fault.Refused(facet.BindAPI(ctx, epoch, apiBindingFor("api-gate", "route-gate"), gate, ""))
	if drained == nil || drained.Reason != "runtime_draining" || drained.Field != "owner" || drained.Detail != "drain started" {
		t.Fatalf("gate refusal = %+v, want runtime_draining on owner", drained)
	}
	if asked != 1 {
		t.Fatalf("gate calls = %d, want 1", asked)
	}
	staleEpoch(t, facet.BindAPI(ctx, epoch+100, apiBindingFor("api-gate", "route-gate"), gate, ""), "stale epoch with draining gate")
	if asked != 1 {
		t.Fatalf("stale epoch invoked gate %d times", asked)
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM sessions WHERE id = 'api-gate') +
		(SELECT COUNT(*) FROM gateway_routing WHERE session_key = 'route-gate')`); n != 0 {
		t.Fatalf("gate-refused bind wrote %d rows", n)
	}
	open = asked + 1
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-gate", "route-gate"), gate, ""); err != nil {
		t.Fatalf("BindAPI with open gate: %v", err)
	}
	if asked != open {
		t.Fatalf("gate calls = %d, want %d", asked, open)
	}
	if stored, err := facet.APIBinding(ctx, "api-gate"); err != nil || stored == nil {
		t.Fatalf("open-gate APIBinding = %+v, %v", stored, err)
	}
}

// BindAPI rolls back all tables atomically if receipt insertion fails.
func TestBindAPIFailedPublicationLeavesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	fencedExec(t, st, `CREATE TRIGGER api_receipt_refused BEFORE INSERT ON api_bindings
		BEGIN SELECT RAISE(ABORT, 'receipt rejected for test'); END`)
	binding := apiBindingFor("api-f1", "route-f1")
	binding.Declared = "conv-f1"
	published := func() int {
		t.Helper()
		return readCount(t, st, `SELECT (SELECT COUNT(*) FROM sessions WHERE id = 'api-f1') +
			(SELECT COUNT(*) FROM gateway_routing WHERE session_key = 'route-f1') +
			(SELECT COUNT(*) FROM api_conversations WHERE declared_key = 'conv-f1') +
			(SELECT COUNT(*) FROM api_bindings WHERE session_id = 'api-f1')`)
	}
	if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err == nil {
		t.Fatal("BindAPI succeeded despite trigger abort")
	}
	if n := published(); n != 0 {
		t.Fatalf("rolled-back bind left %d rows", n)
	}
	fencedExec(t, st, `DROP TRIGGER api_receipt_refused`)
	if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err != nil {
		t.Fatalf("BindAPI after trigger drop: %v", err)
	}
	if n := published(); n != 4 {
		t.Fatalf("published %d rows, want 4", n)
	}
}

// BindAPI preserves full routing entry JSON fields (timestamps, integers, booleans, origin) and indexes the session by source and route.
func TestBindAPIKeepsTheWholeRoutingEntry(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	binding := apiBindingFor("api-rich", "agent:main:api_server:dm:api-rich")
	naive := "2026-09-25T10:00:00.123456"
	for key, value := range map[string]any{"created_at": naive, "updated_at": naive, "session_key": binding.Route, "display_name": "Caller",
		"chat_type": "dm", "input_tokens": 3, "was_auto_reset": false, "origin": binding.Origin} {
		binding.Entry[key] = value
	}
	if err := (bindings{st}).BindAPI(t.Context(), epoch, binding, nil, ""); err != nil {
		t.Fatalf("BindAPI: %v", err)
	}
	entry, err := authority.StoredObject(binding.Entry)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := authority.StoredObject(binding.Origin)
	if err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]string{
		`SELECT entry_json FROM gateway_routing WHERE scope = '' AND session_key = ?`:                    entry,
		`SELECT json_extract(entry_json, '$.created_at') FROM gateway_routing WHERE session_key = ?`:     naive,
		`SELECT json_extract(entry_json, '$.input_tokens') FROM gateway_routing WHERE session_key = ?`:   "3",
		`SELECT json_type(entry_json, '$.was_auto_reset') FROM gateway_routing WHERE session_key = ?`:    "false",
		`SELECT json_extract(entry_json, '$.origin.user_id') FROM gateway_routing WHERE session_key = ?`: "client-1",
		`SELECT id FROM sessions WHERE surface = 'api_server' AND session_key = ?`:                       "api-rich",
		`SELECT origin_json FROM sessions WHERE surface = 'api_server' AND session_key = ?`:              origin,
	} {
		if got := fencedText(t, st, query, binding.Route); got != want {
			t.Fatalf("%s = %q, want %q", query, got, want)
		}
	}
}

// A receipt with no storage_source defaults to API server; an explicit null rejects subsequent binds for any source.
func TestBindAPIRefusesAStoredNullSource(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-n1", "route-n1"), nil, ""); err != nil {
		t.Fatal(err)
	}
	if stored, err := facet.APIBinding(ctx, "api-n1"); err != nil || stored == nil || stored.Source != authority.APISource {
		t.Fatalf("default storage source = %+v, %v", stored, err)
	}
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-n1", "route-n1"), nil, ""); err != nil {
		t.Fatalf("retry over receipt without storage_source: %v", err)
	}
	fencedExec(t, st, `UPDATE api_bindings SET receipt_json = json_set(receipt_json, '$.storage_source', json('null')) WHERE session_id = 'api-n1'`)
	if stored, err := facet.APIBinding(ctx, "api-n1"); err != nil || stored == nil || stored.Source != "" {
		t.Fatalf("null storage_source = %+v, %v", stored, err)
	}
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor("api-n1", "route-n1"), nil, ""), fault.ReasonPermissionDenied,
		"API bind over stored null storage_source")
	room := apiBindingFor("api-n1", "route-n1")
	room.Source, room.Title = authority.RoomSource, "Room"
	refusedWith(t, facet.BindAPI(ctx, epoch, room, nil, ""), fault.ReasonPermissionDenied, "room bind over stored null storage_source")
}

// DeclaredGenerations returns all non-deleted generation numbers for a key base without matching prefix neighbors or LIKE wildcards.
func TestDeclaredGenerations(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	generations := func(base string, want map[int]string, what string) {
		t.Helper()
		held, err := facet.DeclaredGenerations(ctx, base)
		if err != nil || held == nil || !maps.Equal(held, want) {
			t.Fatalf("%s: DeclaredGenerations(%q) = %v, %v, want %v", what, base, held, err, want)
		}
	}
	generations("conv", map[int]string{}, "empty store")
	for id, declared := range map[string]string{
		"api-g0": "conv", "api-g1": authority.GenerationRequest("conv", 1), "api-g2": authority.GenerationRequest("conv", 2),
		"api-g3": authority.GenerationRequest("conv", 3),
		// Malformed generation suffixes under conv, plus conv:1:1 as generation 1 under conv:1.
		"api-pad": "conv:01", "api-sign": "conv:+2", "api-zero": "conv:0", "api-minus": "conv:-1", "api-word": "conv:x", "api-colon": "conv:",
		"api-near": "conv;1", "api-deep": "conv:1:1",
		// Keys sharing prefixes with conv.
		"api-o0": "convo", "api-o1": "convo:1", "api-short": "con:1",
		// Keys containing SQL LIKE wildcards.
		"api-w0": "w_%", "api-w2": authority.GenerationRequest("w_%", 2), "api-wx": "wx%:1", "api-wy": "w_y:1", "api-wz": "w_%z:1",
	} {
		binding := apiBindingFor(id, "route-"+id)
		binding.Declared = declared
		if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err != nil {
			t.Fatalf("BindAPI(%s): %v", id, err)
		}
	}
	generations("conv", map[int]string{0: "api-g0", 1: "api-g1", 2: "api-g2", 3: "api-g3"}, "registered generations")
	generations("convo", map[int]string{0: "api-o0", 1: "api-o1"}, "prefix-sharing conversation")
	generations("con", map[int]string{1: "api-short"}, "base starting at generation 1")
	generations("conv:1", map[int]string{0: "api-g1", 1: "api-deep"}, "nested generation base")
	generations("w_%", map[int]string{0: "api-w0", 2: "api-w2"}, "LIKE wildcards")
	generations("w", map[int]string{}, "prefix-only base")
	// Deleting a generation removes only that entry.
	if _, err := st.Delete(ctx, "api-g2"); err != nil {
		t.Fatal(err)
	}
	generations("conv", map[int]string{0: "api-g0", 1: "api-g1", 3: "api-g3"}, "after deleting generation 2")
	if _, err := st.Delete(ctx, "api-g0"); err != nil {
		t.Fatal(err)
	}
	generations("conv", map[int]string{1: "api-g1", 3: "api-g3"}, "after deleting generation 0")
	generations("none", map[int]string{}, "unknown key")
}

// Rekey migrates declared keys, routes, and API/local receipts to the renamed profile, rolling back cleanly on declared-key conflicts.
func TestRekeyMovesDeclaredKeys(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	// Keys declared and routed within a profile chat namespace.
	conversation := func(profile, name string) string {
		return sessions.ChatKey(profile, authority.APISource, "conversation", name)
	}
	route := func(profile, session string) string {
		return sessions.ChatKey(profile, authority.APISource, "dm", session)
	}
	bind := func(session, profile, declared string) {
		t.Helper()
		binding := apiBindingFor(session, route(profile, session))
		origin := map[string]any{"platform": authority.APISource, "chat_id": session, "chat_type": "dm", "user_id": "client-1",
			"profile": profile}
		binding.Origin, binding.Declared = origin, declared
		binding.Entry["session_key"], binding.Entry["origin"] = route(profile, session), origin
		binding.Receipt["profile_id"], binding.Receipt["declared_key"] = profile, declared
		if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err != nil {
			t.Fatalf("BindAPI(%s): %v", session, err)
		}
	}
	bind("api-w0", "work", conversation("work", "k"))
	bind("api-w1", "work", authority.GenerationRequest(conversation("work", "k"), 1))
	bind("api-p0", "play", conversation("play", "k"))
	bind("api-p1", "play", conversation("play", "j"))
	principal := authority.Principal("uid:7")
	local := authority.LocalID("work", principal, "req-1")
	entry := bindingEntry(local)
	entry["session_key"] = sessions.ChatKey("work", "tui", "dm", local)
	entry["origin"].(map[string]any)["profile"] = "work"
	reservedLocal(t, st, epoch, authority.NewBinding{Profile: "work", Principal: principal, Request: "req-1", Session: local,
		Route: sessions.ChatKey("work", "tui", "dm", local), Entry: entry, Policy: map[string]any{"source": "tui",
			"request_json": `{"model":"model-a"}`, "model": "model-a", "cwd": "/work"}})
	moved := func(what string) {
		t.Helper()
		if held, err := facet.DeclaredGenerations(ctx, conversation("home", "k")); err != nil ||
			!maps.Equal(held, map[int]string{0: "api-w0", 1: "api-w1"}) {
			t.Fatalf("%s: new-profile keys = %v, %v", what, held, err)
		}
		for session, declared := range map[string]string{"api-w0": conversation("home", "k"),
			"api-w1": authority.GenerationRequest(conversation("home", "k"), 1)} {
			if got := fencedText(t, st, `SELECT profile || ' ' || session_key FROM sessions WHERE id = ?`, session); got != "home "+route("home", session) {
				t.Fatalf("%s: row %s = %q", what, session, got)
			}
			receipt, err := facet.APIBinding(ctx, session)
			if err != nil || receipt == nil {
				t.Fatalf("%s: receipt %s = %+v, %v", what, session, receipt, err)
			}
			origin, _ := receipt.Entry["origin"].(map[string]any)
			if receipt.Profile != "home" || receipt.Route != route("home", session) || receipt.Declared != declared ||
				receipt.Entry["session_key"] != route("home", session) || origin["profile"] != "home" {
				t.Fatalf("%s: receipt %s = %+v", what, session, receipt)
			}
			if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_key') FROM gateway_routing WHERE session_key = ?`,
				route("home", session)); got != route("home", session) {
				t.Fatalf("%s: routing entry %s = %q", what, session, got)
			}
		}
	}
	if err := st.Rekey(ctx, "work", "home"); err != nil {
		t.Fatal(err)
	}
	moved("after rekey")
	if held, err := facet.DeclaredGenerations(ctx, conversation("work", "k")); err != nil || len(held) != 0 {
		t.Fatalf("old-profile keys remain: %v, %v", held, err)
	}
	for base, want := range map[string]map[int]string{conversation("play", "k"): {0: "api-p0"}, conversation("play", "j"): {0: "api-p1"}} {
		if held, err := facet.DeclaredGenerations(ctx, base); err != nil || !maps.Equal(held, want) {
			t.Fatalf("unrelated profile key %s = %v, %v", base, held, err)
		}
	}
	if receipt, err := facet.APIBinding(ctx, "api-p0"); err != nil || receipt == nil || receipt.Profile != "play" ||
		receipt.Route != route("play", "api-p0") || receipt.Declared != conversation("play", "k") {
		t.Fatalf("unrelated receipt = %+v, %v", receipt, err)
	}
	// Local receipts update their route and entry profile while keeping the original Profile for LocalID/lineage verification.
	receipt, err := facet.Receipt(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := receipt.Entry["origin"].(map[string]any)
	if movedRoute := sessions.ChatKey("home", "tui", "dm", local); receipt.Route != movedRoute || receipt.Entry["session_key"] != movedRoute ||
		origin["profile"] != "home" || receipt.Profile != "work" || receipt.Target() != local {
		t.Fatalf("local receipt = %+v", receipt)
	}
	if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != local {
		t.Fatalf("ValidateLineage after rekey = %q, %v", tip, err)
	}
	if handed, err := facet.ReleaseHandedOff(ctx, epoch, []string{"tui"}); err != nil || len(handed) != 0 {
		t.Fatalf("ReleaseHandedOff unexpectedly claimed moved route: %v, %v", handed, err)
	}
	// Conflict on target declared key rejects the rekey without modifying any state.
	if err := st.Rekey(ctx, "home", "play"); err == nil || !strings.Contains(err.Error(), "declared conversation") {
		t.Fatalf("conflicting rekey returned %v", err)
	}
	moved("after refused rekey")
	if held, err := facet.DeclaredGenerations(ctx, conversation("play", "k")); err != nil || !maps.Equal(held, map[int]string{0: "api-p0"}) {
		t.Fatalf("refused rekey modified play key: %v, %v", held, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE profile = 'home'`); n != 3 {
		t.Fatalf("refused rekey altered session count = %d, want 3", n)
	}
}

// Clear removes declared keys scoped to the cleared profile's namespace even for moved sessions,
// allowing subsequent binds and rekeys into that name.
func TestClearRemovesDeclaredKeys(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	key := func(profile string) string {
		return sessions.ChatKey(profile, authority.APISource, "conversation", "k")
	}
	for session, at := range map[string][2]string{"api-w0": {"work", "work"}, "api-moved": {"play", "work"}, "api-x0": {"other", "other"}} {
		binding := apiBindingFor(session, sessions.ChatKey(at[1], authority.APISource, "dm", session))
		binding.Declared, binding.Receipt["profile_id"] = key(at[1])+":"+session, at[0]
		if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Clear(ctx, "work"); err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM api_conversations WHERE substr(declared_key, 1, ?) = ?`, len(sessions.ChatNamespace("work")), sessions.ChatNamespace("work")); n != 0 {
		t.Fatalf("cleared profile retained %d declared keys", n)
	}
	if held, found, err := facet.DeclaredSession(ctx, key("other")+":api-x0"); err != nil || !found || held != "api-x0" {
		t.Fatalf("unrelated declared key = %q, %v, %v", held, found, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'api-moved'`); n != 1 {
		t.Fatal("moved session was removed with cleared profile")
	}
	if err := facet.BindAPI(ctx, epoch, func() authority.NewAPIBinding {
		binding := apiBindingFor("api-x1", sessions.ChatKey("other", authority.APISource, "dm", "api-x1"))
		binding.Declared, binding.Receipt["profile_id"] = key("other")+":api-moved", "other"
		return binding
	}(), nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Rekey(ctx, "other", "work"); err != nil {
		t.Fatalf("rekey into cleared profile failed: %v", err)
	}
	if held, found, err := facet.DeclaredSession(ctx, key("work")+":api-moved"); err != nil || !found || held != "api-x1" {
		t.Fatalf("rekeyed declared key = %q, %v, %v", held, found, err)
	}
}
