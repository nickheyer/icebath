package sessions

import (
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
)

// apiBindingFor returns a valid API binding of the session on the route, with a routing entry that carries a field of its own
func apiBindingFor(session, route string) authority.NewAPIBinding {
	entry := map[string]any{"session_id": session, "created_at": "2026-01-02T03:04:05+00:00", "updated_at": "2026-01-02T03:04:05+00:00",
		"platform": "api_server", "extra": map[string]any{"kept": true}}
	return authority.NewAPIBinding{Session: session, Route: route, Source: authority.APISource,
		Origin: map[string]any{"user_id": "client-1", "platform": "api_server"}, Entry: entry,
		Receipt: map[string]any{"profile_id": "default", "session_id": session, "route": route, "entry": entry},
		Started: time.Unix(1700000000, 0)}
}

// A bind publishes the row, its route columns, the routing entry as given, the declared key and the receipt in one write, and a stored
// receipt is kept and checked: the same bind writes nothing, another storage source is permission_denied and another declared key is
// admission_conflict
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
	// The row starts at the binding's start time and keeps the origin, and the routing index keeps the entry, each as the binding gave it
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
		t.Fatalf("APIBinding of an unbound session = %+v, %v", missing, err)
	}
	if _, found, err := facet.DeclaredSession(t.Context(), "conv-none"); err != nil || found {
		t.Fatalf("DeclaredSession of an unknown key = %v, %v", found, err)
	}
	kept := fencedText(t, st, `SELECT receipt_json FROM api_bindings WHERE session_id = ?`, "api-s1")
	again := apiBindingFor("api-s1", "agent:main:api:api-s1")
	again.Entry["platform"] = "changed"
	again.Receipt = map[string]any{"profile_id": "another", "session_id": "api-s1", "route": "another-route", "entry": map[string]any{}}
	if err := facet.BindAPI(t.Context(), epoch, again, nil, ""); err != nil {
		t.Fatalf("BindAPI of a bound session: %v", err)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.platform') FROM gateway_routing WHERE session_key = ?`, binding.Route); got != "api_server" {
		t.Fatalf("a kept receipt rewrote the routing entry: %q", got)
	}
	if got := fencedText(t, st, `SELECT receipt_json FROM api_bindings WHERE session_id = ?`, "api-s1"); got != kept {
		t.Fatalf("a bind of a bound session rewrote its receipt: %s, want %s", got, kept)
	}
	room := apiBindingFor("api-s1", "agent:main:api:api-s1")
	room.Source, room.Title = authority.RoomSource, "Room"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, room, nil, ""), fault.ReasonPermissionDenied, "another storage source")
	other := apiBindingFor("api-s1", "agent:main:api:api-s1")
	other.Declared = "conv-2"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, other, nil, ""), fault.ReasonAdmissionConflict, "another declared key")
	if _, found, err := facet.DeclaredSession(t.Context(), "conv-2"); err != nil || found {
		t.Fatalf("a bind refused for its declared key registered the key: %v, %v", found, err)
	}
}

// Every refusal writes nothing, and the order holds: malformed fields before the store, the epoch first in the write and before a stored
// receipt, the gate right after it, then the deletion fence, the moved chain, the declared key and the row of another source
func TestBindAPIRefusalsWriteNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	empty := apiBindingFor("api-x", "")
	refusedWith(t, facet.BindAPI(ctx, epoch, empty, nil, ""), fault.ReasonInvalidParams, "an empty route")
	unnamed := apiBindingFor("api-x", "route-x")
	delete(unnamed.Receipt, "profile_id")
	refusedWith(t, facet.BindAPI(ctx, epoch, unnamed, nil, ""), fault.ReasonInvalidParams, "a receipt without its profile")
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-kept", "route-kept"), nil, ""); err != nil {
		t.Fatal(err)
	}
	staleEpoch(t, facet.BindAPI(ctx, epoch+100, apiBindingFor("api-kept", "route-kept"), nil, ""), "a stale epoch before the stored receipt")
	gate := authority.GateRefusal{Reason: fault.ReasonQueueFull, Field: "session_id", Detail: "the owner is draining"}.Gate()
	staleEpoch(t, facet.BindAPI(ctx, epoch+100, apiBindingFor("api-x", "route-x"), gate, ""), "a stale epoch before the gate")
	gated, _ := fault.Refused(facet.BindAPI(ctx, epoch, apiBindingFor("api-x", "route-x"), gate, ""))
	if gated == nil || gated.Reason != fault.ReasonQueueFull || gated.Field != "session_id" || gated.Detail != "the owner is draining" {
		t.Fatalf("the gate refused with %+v, want its own reason, field and detail", gated)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('api-gone', ?, 0)`, now())
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor("api-gone", "route-gone"), nil, ""), fault.ReasonNotFound, "a retired id")
	root := "api-root"
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 1)`, root, now())
	third := authority.APIGeneration(root, 2)
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor(third, "route-third"), nil, root), fault.ReasonChainMoved,
		"a passed generation without its marker")
	if got := fencedText(t, st, `SELECT expires FROM retired_sessions WHERE session_id = ?`, root); got != "1" {
		t.Fatalf("a refused bind made a passed marker permanent: expires = %s", got)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 1)`, authority.APIGeneration(root, 1), now())
	if err := facet.BindAPI(ctx, epoch, apiBindingFor(third, "route-third"), nil, root); err != nil {
		t.Fatalf("BindAPI after a walk over live markers: %v", err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM retired_sessions WHERE session_id IN (?, ?) AND expires = 0`, root,
		authority.APIGeneration(root, 1)); n != 2 {
		t.Fatalf("the passed markers left permanent = %d, want 2", n)
	}
	taken := apiBindingFor("api-y", "route-y")
	taken.Declared = "conv-1"
	held := apiBindingFor("api-z", "route-z")
	held.Declared = "conv-1"
	if err := facet.BindAPI(ctx, epoch, held, nil, ""); err != nil {
		t.Fatal(err)
	}
	refusedWith(t, facet.BindAPI(ctx, epoch, taken, nil, ""), fault.ReasonAdmissionConflict, "a declared key of another session")
	if holder, found, err := facet.DeclaredSession(ctx, "conv-1"); err != nil || !found || holder != "api-z" {
		t.Fatalf("a refused bind moved the declared key to %q, %v, %v", holder, found, err)
	}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, started_at) VALUES ('api-tui', 'default', 'tui', 'tui', 1)`)
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor("api-tui", "route-tui"), nil, ""), fault.ReasonPermissionDenied,
		"a row of another source")
	// The declared key is free when the row is read, so the refusal for the row also takes back the key the same write reserved
	native := apiBindingFor("api-tui", "route-tui")
	native.Declared = "conv-native"
	refusedWith(t, facet.BindAPI(ctx, epoch, native, nil, ""), fault.ReasonPermissionDenied, "a row of another source under a declared key")
	if _, found, err := facet.DeclaredSession(ctx, "conv-native"); err != nil || found {
		t.Fatalf("a bind refused for its row registered its declared key: %v, %v", found, err)
	}
	for _, id := range []string{"api-x", "api-gone", "api-y"} {
		if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id); n != 0 {
			t.Fatalf("a refused bind of %s wrote its row", id)
		}
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM api_bindings WHERE session_id IN ('api-x', 'api-gone', 'api-y', 'api-tui')`); n != 0 {
		t.Fatalf("refused binds wrote %d receipts", n)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key IN ('route-x', 'route-gone', 'route-y', 'route-tui')`); n != 0 {
		t.Fatalf("refused binds wrote %d routes", n)
	}
}

// A room binding hides its row and owns its title: a row with another title and another session that holds the title refuse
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
		t.Fatalf("room row hidden = %s, title = %q", hidden, title)
	}
	other := apiBindingFor("room_two", "route-room-two")
	other.Source, other.Title = authority.RoomSource, "Planning room"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, other, nil, ""), fault.ReasonAdmissionConflict, "a title another session holds")
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, title, started_at) VALUES ('room_three', 'default', ?, ?, 'Old', 1)`,
		authority.RoomSource, authority.RoomSource)
	renamed := apiBindingFor("room_three", "route-room-three")
	renamed.Source, renamed.Title = authority.RoomSource, "New"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, renamed, nil, ""), fault.ReasonAdmissionConflict, "a row with another title")
}

// A row on another session key adopts only the declared or the checked key, which the registry then keeps, and a route that an unbound
// session holds is taken back while one that a bound session holds refuses
func TestBindAPIAdoptsTheKeyAndTakesTheRouteBack(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, session_key, started_at) VALUES ('api-keyed', 'default', ?, ?, 'old-key', 1)`,
		authority.APISource, authority.APISource)
	refusedWith(t, facet.BindAPI(t.Context(), epoch, apiBindingFor("api-keyed", "route-keyed"), nil, ""), fault.ReasonAdmissionConflict,
		"a row on another key without that key")
	wrong := apiBindingFor("api-keyed", "route-keyed")
	wrong.Caller = "another-key"
	refusedWith(t, facet.BindAPI(t.Context(), epoch, wrong, nil, ""), fault.ReasonAdmissionConflict, "a row on another key with a wrong key")
	keyed := apiBindingFor("api-keyed", "route-keyed")
	keyed.Caller = "old-key"
	if err := facet.BindAPI(t.Context(), epoch, keyed, nil, ""); err != nil {
		t.Fatalf("BindAPI with the row's own key: %v", err)
	}
	if got := fencedText(t, st, `SELECT session_key FROM sessions WHERE id = 'api-keyed'`); got != "route-keyed" {
		t.Fatalf("the adopted row is on the session key %q, want its route", got)
	}
	if held, found, _ := facet.DeclaredSession(t.Context(), "old-key"); !found || held != "api-keyed" {
		t.Fatalf("the adopted key is registered to %q, %v", held, found)
	}
	if stored, _ := facet.APIBinding(t.Context(), "api-keyed"); stored == nil || stored.Declared != "old-key" {
		t.Fatalf("the receipt of an adopted key = %+v", stored)
	}
	fencedExec(t, st, `INSERT INTO gateway_routing (scope, session_key, entry_json, updated_at) VALUES ('', 'route-heal', '{"session_id":"heal-1"}', 1)`)
	if err := facet.BindAPI(t.Context(), epoch, apiBindingFor("api-healed", "route-heal"), nil, ""); err != nil {
		t.Fatalf("BindAPI over an unbound holder: %v", err)
	}
	if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_id') FROM gateway_routing WHERE session_key = 'route-heal'`); got != "api-healed" {
		t.Fatalf("the route was not taken back: it names %q", got)
	}
	fencedExec(t, st, `UPDATE gateway_routing SET entry_json = '{"session_id":"api-keyed"}' WHERE session_key = 'route-heal'`)
	fencedExec(t, st, `DELETE FROM api_bindings WHERE session_id = 'api-healed'`)
	refusedWith(t, facet.BindAPI(t.Context(), epoch, apiBindingFor("api-healed", "route-heal"), nil, ""), fault.ReasonAdmissionConflict,
		"a route a bound session holds")
}

// A room title is held within one profile, as every title is: the members of one room in two profiles each bind the room's title to
// their own hidden session, and a second session of one profile is refused it and writes nothing. The stored receipt reads back the
// room's storage source and the identity its session id is derived from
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
			t.Fatalf("BindAPI(%s) in the profile %s: %v", session, profile, err)
		}
		if got := fencedText(t, st, `SELECT profile || ' ' || surface || ' ' || hidden || ' ' || title FROM sessions WHERE id = ?`,
			session); got != profile+" "+authority.RoomSource+" 1 Group: r" {
			t.Fatalf("the room row of %s is %q", session, got)
		}
		stored, err := facet.APIBinding(ctx, session)
		if err != nil || stored == nil || stored.Source != authority.RoomSource || stored.Room == nil ||
			*stored.Room != [4]string{"home", "r", "member-" + profile, profile} || stored.RoomGeneration != 0 {
			t.Fatalf("the receipt of %s is %+v, %v", session, stored, err)
		}
	}
	refusedWith(t, facet.BindAPI(ctx, epoch, member("room_work_two", "work"), nil, ""), fault.ReasonAdmissionConflict,
		"a title another session of the profile holds")
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM sessions WHERE id = 'room_work_two') +
		(SELECT COUNT(*) FROM gateway_routing WHERE session_key = 'route-room_work_two') +
		(SELECT COUNT(*) FROM api_bindings WHERE session_id = 'room_work_two')`); n != 0 {
		t.Fatalf("a bind refused for its title wrote %d rows", n)
	}
	// A row that exists is judged in its own profile, whatever profile the receipt of the bind names
	fencedExec(t, st, `INSERT INTO sessions (id, profile, source, surface, title, started_at) VALUES ('room_moved', 'elsewhere', ?, ?, 'Group: r', 1)`,
		authority.RoomSource, authority.RoomSource)
	if err := facet.BindAPI(ctx, epoch, member("room_moved", "work"), nil, ""); err != nil {
		t.Fatalf("BindAPI of a titled row of a third profile: %v", err)
	}
}

// The gate is asked inside the write, after the epoch and on the attempt that binds. A gate that answers a refusal there stops the bind
// with its own reason, field and detail before anything is written, a stale epoch is refused without asking it, and a gate that answers
// nil lets the bind through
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
		t.Fatalf("a draining gate refused with %+v, want its own reason, field and detail", drained)
	}
	if asked != 1 {
		t.Fatalf("the gate was asked %d times in one write, want 1", asked)
	}
	staleEpoch(t, facet.BindAPI(ctx, epoch+100, apiBindingFor("api-gate", "route-gate"), gate, ""), "a stale epoch under a draining gate")
	if asked != 1 {
		t.Fatalf("a write with a stale epoch asked the gate: %d times asked", asked)
	}
	if n := readCount(t, st, `SELECT (SELECT COUNT(*) FROM sessions WHERE id = 'api-gate') +
		(SELECT COUNT(*) FROM gateway_routing WHERE session_key = 'route-gate')`); n != 0 {
		t.Fatalf("a bind the gate refused wrote %d rows", n)
	}
	open = asked + 1
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-gate", "route-gate"), gate, ""); err != nil {
		t.Fatalf("BindAPI under an open gate: %v", err)
	}
	if asked != open {
		t.Fatalf("the bind under an open gate asked it %d times, want %d", asked, open)
	}
	if stored, err := facet.APIBinding(ctx, "api-gate"); err != nil || stored == nil {
		t.Fatalf("the bind under an open gate stored %+v, %v", stored, err)
	}
}

// A bind is one write: when the statement that stores its receipt fails, nothing of the write stays, neither the row, the route, the
// declared key nor the receipt, and the same bind then publishes all four
func TestBindAPIFailedPublicationLeavesNothing(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	fencedExec(t, st, `CREATE TRIGGER api_receipt_refused BEFORE INSERT ON api_bindings
		BEGIN SELECT RAISE(ABORT, 'the receipt was refused for the test'); END`)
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
		t.Fatal("a bind whose receipt the store did not take succeeded")
	}
	if n := published(); n != 0 {
		t.Fatalf("a failed bind left %d of its rows", n)
	}
	fencedExec(t, st, `DROP TRIGGER api_receipt_refused`)
	if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err != nil {
		t.Fatalf("BindAPI after the failed one: %v", err)
	}
	if n := published(); n != 4 {
		t.Fatalf("the bind published %d of its four rows", n)
	}
}

// The routing index keeps the routing entry whole as the binding gave it, a stamp without an offset, a number and a flag included, and
// the row is found again by its source and its route with the origin it was bound with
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

// A stored receipt that leaves the storage source out is an API server's, and one that stores null names no source, so no later bind
// of the session matches it, whatever source the bind names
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
		t.Fatalf("a receipt without a storage source reads as %+v, %v", stored, err)
	}
	if err := facet.BindAPI(ctx, epoch, apiBindingFor("api-n1", "route-n1"), nil, ""); err != nil {
		t.Fatalf("the same bind over a receipt without a storage source: %v", err)
	}
	fencedExec(t, st, `UPDATE api_bindings SET receipt_json = json_set(receipt_json, '$.storage_source', json('null')) WHERE session_id = 'api-n1'`)
	if stored, err := facet.APIBinding(ctx, "api-n1"); err != nil || stored == nil || stored.Source != "" {
		t.Fatalf("a receipt with a null storage source reads as %+v, %v", stored, err)
	}
	refusedWith(t, facet.BindAPI(ctx, epoch, apiBindingFor("api-n1", "route-n1"), nil, ""), fault.ReasonPermissionDenied,
		"an API bind over a stored null storage source")
	room := apiBindingFor("api-n1", "route-n1")
	room.Source, room.Title = authority.RoomSource, "Room"
	refusedWith(t, facet.BindAPI(ctx, epoch, room, nil, ""), fault.ReasonPermissionDenied, "a room bind over a stored null storage source")
}

// The generations of a declared key come back by their numbers, also past the gaps that deleted sessions left. A key that only starts
// like a generation, the key of a conversation whose key starts with the same text and a key that LIKE would match are keys of their
// own, and a store that holds none gives an empty map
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
	generations("conv", map[int]string{}, "an empty store")
	for id, declared := range map[string]string{
		"api-g0": "conv", "api-g1": authority.GenerationRequest("conv", 1), "api-g2": authority.GenerationRequest("conv", 2),
		"api-g3": authority.GenerationRequest("conv", 3),
		// Keys that start like a generation of conv and name none, the last one the first generation of the base conv:1
		"api-pad": "conv:01", "api-sign": "conv:+2", "api-zero": "conv:0", "api-minus": "conv:-1", "api-word": "conv:x", "api-colon": "conv:",
		"api-near": "conv;1", "api-deep": "conv:1:1",
		// Conversations whose keys start with the same text
		"api-o0": "convo", "api-o1": "convo:1", "api-short": "con:1",
		// A key that holds the wildcards of LIKE, and keys that the pattern w_%:% would match
		"api-w0": "w_%", "api-w2": authority.GenerationRequest("w_%", 2), "api-wx": "wx%:1", "api-wy": "w_y:1", "api-wz": "w_%z:1",
	} {
		binding := apiBindingFor(id, "route-"+id)
		binding.Declared = declared
		if err := facet.BindAPI(ctx, epoch, binding, nil, ""); err != nil {
			t.Fatalf("BindAPI(%s): %v", id, err)
		}
	}
	generations("conv", map[int]string{0: "api-g0", 1: "api-g1", 2: "api-g2", 3: "api-g3"}, "the held generations")
	generations("convo", map[int]string{0: "api-o0", 1: "api-o1"}, "a conversation whose key starts with another's")
	generations("con", map[int]string{1: "api-short"}, "a base that only holds a later generation")
	generations("conv:1", map[int]string{0: "api-g1", 1: "api-deep"}, "a base that is a generation of another")
	generations("w_%", map[int]string{0: "api-w0", 2: "api-w2"}, "a key with the wildcards of LIKE")
	generations("w", map[int]string{}, "a base that only starts the held keys")
	// A deleted session takes its generation with it, and every other generation still comes back
	if _, err := st.Delete(ctx, "api-g2"); err != nil {
		t.Fatal(err)
	}
	generations("conv", map[int]string{0: "api-g0", 1: "api-g1", 3: "api-g3"}, "after the session of generation 2 was deleted")
	if _, err := st.Delete(ctx, "api-g0"); err != nil {
		t.Fatal(err)
	}
	generations("conv", map[int]string{1: "api-g1", 3: "api-g3"}, "after the session of generation 0 was deleted")
	generations("none", map[int]string{}, "an unknown key")
}

// A profile that moves takes its declared conversation keys along, the sessions they name stay the same, and the receipts of its API and
// local conversations keep naming the routes, routing entries and keys that moved. A declared key the new name holds already refuses the
// move, which then changes nothing
func TestRekeyMovesDeclaredKeys(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	epoch := begunEpoch(t, st, "api")
	facet := bindings{st}
	ctx := t.Context()
	// The keys the API server declares and routes conversations under in the chat namespace of a profile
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
			t.Fatalf("%s: the key of the new name holds %v, %v", what, held, err)
		}
		for session, declared := range map[string]string{"api-w0": conversation("home", "k"),
			"api-w1": authority.GenerationRequest(conversation("home", "k"), 1)} {
			if got := fencedText(t, st, `SELECT profile || ' ' || session_key FROM sessions WHERE id = ?`, session); got != "home "+route("home", session) {
				t.Fatalf("%s: the row of %s is on %q", what, session, got)
			}
			receipt, err := facet.APIBinding(ctx, session)
			if err != nil || receipt == nil {
				t.Fatalf("%s: the receipt of %s is %+v, %v", what, session, receipt, err)
			}
			origin, _ := receipt.Entry["origin"].(map[string]any)
			if receipt.Profile != "home" || receipt.Route != route("home", session) || receipt.Declared != declared ||
				receipt.Entry["session_key"] != route("home", session) || origin["profile"] != "home" {
				t.Fatalf("%s: the receipt of %s is %+v", what, session, receipt)
			}
			if got := fencedText(t, st, `SELECT json_extract(entry_json, '$.session_key') FROM gateway_routing WHERE session_key = ?`,
				route("home", session)); got != route("home", session) {
				t.Fatalf("%s: the routing entry of %s names %q", what, session, got)
			}
		}
	}
	if err := st.Rekey(ctx, "work", "home"); err != nil {
		t.Fatal(err)
	}
	moved("the move")
	if held, err := facet.DeclaredGenerations(ctx, conversation("work", "k")); err != nil || len(held) != 0 {
		t.Fatalf("the key of the old name still holds %v, %v", held, err)
	}
	for base, want := range map[string]map[int]string{conversation("play", "k"): {0: "api-p0"}, conversation("play", "j"): {0: "api-p1"}} {
		if held, err := facet.DeclaredGenerations(ctx, base); err != nil || !maps.Equal(held, want) {
			t.Fatalf("the key %s of another profile holds %v, %v", base, held, err)
		}
	}
	if receipt, err := facet.APIBinding(ctx, "api-p0"); err != nil || receipt == nil || receipt.Profile != "play" ||
		receipt.Route != route("play", "api-p0") || receipt.Declared != conversation("play", "k") {
		t.Fatalf("the receipt of another profile is %+v, %v", receipt, err)
	}
	// The local receipt takes its route and its entry along and keeps the profile its id is derived from, so its lineage still holds and
	// no chat lane reads as having taken the conversation over
	receipt, err := facet.Receipt(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	origin, _ := receipt.Entry["origin"].(map[string]any)
	if movedRoute := sessions.ChatKey("home", "tui", "dm", local); receipt.Route != movedRoute || receipt.Entry["session_key"] != movedRoute ||
		origin["profile"] != "home" || receipt.Profile != "work" || receipt.Target() != local {
		t.Fatalf("the local receipt is %+v", receipt)
	}
	if tip, err := facet.ValidateLineage(ctx, receipt); err != nil || tip != local {
		t.Fatalf("ValidateLineage of the moved local receipt = %q, %v", tip, err)
	}
	if handed, err := facet.ReleaseHandedOff(ctx, epoch, []string{"tui"}); err != nil || len(handed) != 0 {
		t.Fatalf("the moved route read as a lane that took the conversation over: %v, %v", handed, err)
	}
	// A declared key the new name holds already refuses the move, and the refused move changes nothing
	if err := st.Rekey(ctx, "home", "play"); err == nil || !strings.Contains(err.Error(), "declared conversation") {
		t.Fatalf("a move onto a held declared key gave %v", err)
	}
	moved("the refused move")
	if held, err := facet.DeclaredGenerations(ctx, conversation("play", "k")); err != nil || !maps.Equal(held, map[int]string{0: "api-p0"}) {
		t.Fatalf("a refused move changed the key of the other profile: %v, %v", held, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE profile = 'home'`); n != 3 {
		t.Fatalf("a refused move left %d sessions on the old name, want 3", n)
	}
}

// A removed profile takes the declared keys of its namespace along, also one whose session moved to another profile, so a rename onto
// the removed name finds none of them in the way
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
		t.Fatalf("the removed profile left %d declared keys", n)
	}
	if held, found, err := facet.DeclaredSession(ctx, key("other")+":api-x0"); err != nil || !found || held != "api-x0" {
		t.Fatalf("the key of another profile is %q, %v, %v", held, found, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'api-moved'`); n != 1 {
		t.Fatal("the session that moved away went with the removed profile")
	}
	if err := facet.BindAPI(ctx, epoch, func() authority.NewAPIBinding {
		binding := apiBindingFor("api-x1", sessions.ChatKey("other", authority.APISource, "dm", "api-x1"))
		binding.Declared, binding.Receipt["profile_id"] = key("other")+":api-moved", "other"
		return binding
	}(), nil, ""); err != nil {
		t.Fatal(err)
	}
	if err := st.Rekey(ctx, "other", "work"); err != nil {
		t.Fatalf("a rename onto the removed name was refused: %v", err)
	}
	if held, found, err := facet.DeclaredSession(ctx, key("work")+":api-moved"); err != nil || !found || held != "api-x1" {
		t.Fatalf("the renamed key is %q, %v, %v", held, found, err)
	}
}
