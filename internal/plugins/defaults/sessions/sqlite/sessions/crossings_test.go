package sessions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// crossingStore opens a store under a new folder whose profiles are default, work and home, and returns it with the path of its file,
// which no read made yet. The host answers whether a profile exists as it does in production, so a chat key of any other profile, such
// as ghost, names a profile that does not exist
func crossingStore(t *testing.T) (*store, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsServer})
	if err != nil {
		t.Fatal(err)
	}
	host.Running(self)
	sqliteconfig.Register(cfg)
	Register(&host.Registry, cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"default", "work", "home"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	host.Profiling(func(name string) bool { return name == "default" || cfg.Exists(name) })
	opened, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		self.Close()
		cfg.Close()
	})
	st := opened.(*store)
	path, err := st.file()
	if err != nil {
		t.Fatal(err)
	}
	return st, path
}

// crossingSession creates the session with the id on the profile, from the telegram app, started the given seconds after a fixed time,
// with the chat key when it is not empty and as a branch of the parent when that is not empty, and the messages
func crossingSession(t *testing.T, st *store, id, profile string, second int64, key, parent string, messages ...*sessionsv1.Message) {
	t.Helper()
	session := &sessionsv1.Session{Id: id, Profile: profile, Source: "telegram", Created: timestampOf(time.Unix(1_700_000_000+second, 0))}
	if key != "" {
		session.Peer = &sessionsv1.Peer{SessionKey: key, ChatId: "7"}
	}
	if parent != "" {
		session.Relation, session.ParentId = sessions.RelationBranch, parent
	}
	if _, err := st.Create(t.Context(), session, messages...); err != nil {
		t.Fatal(err)
	}
}

// crossingRoute saves the route of the chat key in the scope, whose entry names the session and carries the chat key and the profile the
// key belongs to, as a chat app writes it
func crossingRoute(t *testing.T, st *store, scope, key, session string) {
	t.Helper()
	owner, _ := KeyProfile(key)
	entry, err := json.Marshal(map[string]any{"session_key": key, "session_id": session, "profile": owner, "sent": 12})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRoute(t.Context(), scope, key, string(entry)); err != nil {
		t.Fatal(err)
	}
}

// storedObject returns the stored JSON object that the query reads, and fails the test when it is not one
func storedObject(t *testing.T, st *store, query string, args ...any) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal([]byte(fencedText(t, st, query, args...)), &object); err != nil {
		t.Fatalf("%s %v does not read as a JSON object: %v", query, args, err)
	}
	return object
}

// The profile of a chat key is the reverse of sessions.ChatNamespace for a key of at least three parts in an agent namespace, and a key
// moved into a profile namespace keeps what follows the namespace it left (upstream session_key_profile and
// profile_from_session_key_namespace)
func TestKeyProfileReadsTheChatNamespace(t *testing.T) {
	for key, want := range map[string]string{"agent:main:telegram:dm:1": "default", "agent:main~:telegram:dm:1": "main",
		"agent:work:telegram:dm:1": "work", "agent:work:": "work", "agent:default:x": "default"} {
		if got, ok := KeyProfile(key); !ok || got != want {
			t.Fatalf("KeyProfile(%q) = %q, %v, want %q", key, got, ok, want)
		}
	}
	for _, key := range []string{"", "agent:work", "agent::x", "room_abc", "Agent:work:x", "agents:work:x"} {
		if got, ok := KeyProfile(key); ok {
			t.Fatalf("KeyProfile(%q) = %q, want no profile", key, got)
		}
	}
	for _, profile := range []string{"default", "main", "work"} {
		key := sessions.ChatKey(profile, "telegram", "dm", "1")
		if got, ok := KeyProfile(key); !ok || got != profile {
			t.Fatalf("KeyProfile(%q) = %q, %v, the reverse of ChatKey for %s", key, got, ok, profile)
		}
	}
	moves := []struct{ key, profile, want string }{
		{"agent:work:telegram:dm:1", "home", "agent:home:telegram:dm:1"},
		{"agent:main:telegram:dm:1", "main", "agent:main~:telegram:dm:1"},
		{"agent:main~:telegram:dm:1", "default", "agent:main:telegram:dm:1"},
		{"agent:home:telegram:dm:1", "home", "agent:home:telegram:dm:1"},
		{"agent:ghost:", "work", "agent:work:"},
	}
	for _, move := range moves {
		if got, ok := rehomed(move.key, move.profile); !ok || got != move.want {
			t.Fatalf("rehomed(%q, %q) = %q, %v, want %q", move.key, move.profile, got, ok, move.want)
		}
	}
	if got, ok := rehomed("room_abc", "work"); ok || got != "room_abc" {
		t.Fatalf("a key in no profile namespace was rehomed to %q, %v", got, ok)
	}
}

// Crossed lists each kind in the order the sessions started: a parent in another profile; a route of another profile that leads into a
// session, once for each such profile even when several routes of one profile lead there; and every other session whose chat key lies in
// another profile's namespace, a profile that does not exist included. A key in no profile namespace and a route in the session's own
// namespace cross nothing. Each crossing counts every message row of its session and marks a session the admission or worker ledger refers
// to (upstream find_crossed_profile_sessions)
func TestCrossedListsEachKind(t *testing.T) {
	st, _ := crossingStore(t)
	ctx := t.Context()
	said := func(text string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: text}
	}
	crossingSession(t, st, "p-work", "work", 1, "", "")
	crossingSession(t, st, "c-cross", "default", 2, "", "p-work")
	crossingSession(t, st, "r-fine", "default", 3, "agent:main:telegram:dm:1", "")
	crossingRoute(t, st, "telegram", "agent:main:telegram:dm:1", "r-fine")
	crossingSession(t, st, "m-key", "default", 4, "agent:work:telegram:dm:2", "")
	crossingSession(t, st, "x-routed", "default", 5, "agent:main:telegram:dm:3", "", said("one"), said("two"))
	crossingRoute(t, st, "telegram", "agent:work:telegram:dm:3", "x-routed")
	crossingRoute(t, st, "", "room_1", "x-routed")
	crossingSession(t, st, "y-both", "home", 6, "agent:work:telegram:dm:4", "")
	crossingRoute(t, st, "telegram", "agent:work:telegram:dm:4", "y-both")
	crossingRoute(t, st, "said", "agent:work:telegram:dm:4", "y-both")
	crossingRoute(t, st, "telegram", "agent:main:telegram:dm:4", "y-both")
	crossingSession(t, st, "z-ghost", "default", 7, "agent:ghost:telegram:dm:5", "")
	crossingSession(t, st, "k-other", "default", 8, "room_abc", "")
	fencedExec(t, st, `INSERT INTO admissions (admission_id, request_id, principal_id, session_id, lineage_json, payload_json, payload_digest,
		intent, status, created_at) VALUES ('adm-m', 'req-m', 'p', 'm-key', '[]', '{}', 'd', 'queue', 'terminal', 1)`)
	fencedExec(t, st, `INSERT INTO worker_executions (execution_id, session_id, kind, owner_epoch, generation, status, adoption_digest)
		VALUES ('exec-z', 'z-ghost', 'child', 1, 1, 'terminal', 'd')`)
	got, err := admin{st}.Crossed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	parents := []sessions.Crossing{{Session: "c-cross", Profile: "default", Parent: "p-work", ParentProfile: "work"}}
	if !slices.Equal(got.Parents, parents) {
		t.Fatalf("the crossed parents are %+v, want %+v", got.Parents, parents)
	}
	routed := []sessions.Crossing{
		{Session: "x-routed", Profile: "default", Key: "agent:main:telegram:dm:3", KeyProfile: "work", Messages: 2},
		{Session: "y-both", Profile: "home", Key: "agent:work:telegram:dm:4", KeyProfile: "default"},
		{Session: "y-both", Profile: "home", Key: "agent:work:telegram:dm:4", KeyProfile: "work"},
	}
	if !slices.Equal(got.Routed, routed) {
		t.Fatalf("the routed crossings are %+v, want %+v", got.Routed, routed)
	}
	mislabelled := []sessions.Crossing{
		{Session: "m-key", Profile: "default", Key: "agent:work:telegram:dm:2", KeyProfile: "work", Ledgered: true},
		{Session: "z-ghost", Profile: "default", Key: "agent:ghost:telegram:dm:5", KeyProfile: "ghost", Ledgered: true},
	}
	if !slices.Equal(got.Mislabelled, mislabelled) {
		t.Fatalf("the mislabelled sessions are %+v, want %+v", got.Mislabelled, mislabelled)
	}
}

// A store with no file reads empty and its fixers change nothing, and none of them makes the file (upstream
// test_a_read_only_handle_on_a_missing_store_reads_empty_and_creates_nothing)
func TestProfileRepairReadsNothingWithoutAFile(t *testing.T) {
	st, path := crossingStore(t)
	ctx := t.Context()
	a := admin{st}
	if got, err := a.Crossed(ctx); err != nil || len(got.Parents)+len(got.Routed)+len(got.Mislabelled) != 0 {
		t.Fatalf("Crossed of a store with no file = %+v, %v", got, err)
	}
	if rows, err := a.RoutingRows(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("RoutingRows of a store with no file = %v, %v", rows, err)
	}
	if row, ok, err := a.RoutingRow(ctx, "telegram", []string{"agent:main:telegram:dm:1"}); err != nil || ok {
		t.Fatalf("RoutingRow of a store with no file = %+v, %v, %v", row, ok, err)
	}
	if n, err := a.MessageRows(ctx, "x"); err != nil || n != 0 {
		t.Fatalf("MessageRows of a store with no file = %d, %v", n, err)
	}
	if found, err := a.ChatProfiles(ctx, "telegram", "1"); err != nil || len(found) != 0 {
		t.Fatalf("ChatProfiles of a store with no file = %v, %v", found, err)
	}
	if n, err := a.Relabel(ctx, []string{"x"}); err != nil || n != 0 {
		t.Fatalf("Relabel on a store with no file = %d, %v", n, err)
	}
	if n, err := a.Sever(ctx, []string{"x"}); err != nil || n != 0 {
		t.Fatalf("Sever on a store with no file = %d, %v", n, err)
	}
	if n, err := a.DropRoutingRows(ctx, []sessions.RoutingRow{{Scope: "telegram", Key: "agent:main:telegram:dm:1"}}); err != nil || n != 0 {
		t.Fatalf("DropRoutingRows on a store with no file = %d, %v", n, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the profile repair made %s: %v", path, err)
	}
}

// The routing rows read every scope in order, and RoutingRow answers the first key that has a row. AddRoutingRows keeps a row the store
// has for the key, leaves out a row without a key, skips an entry that names a retired session and refuses an entry that is not JSON,
// writing nothing then, and DropRoutingRows deletes by scope and key (upstream list_gateway_routing_rows, gateway_routing_row,
// insert_gateway_routing_rows_if_absent and delete_gateway_routing_rows)
func TestRoutingRowsReadAddAndDrop(t *testing.T) {
	st, _ := crossingStore(t)
	ctx := t.Context()
	a := admin{st}
	before := time.Now().Add(-time.Second)
	for _, route := range [][3]string{{"telegram", "agent:main:telegram:dm:1", `{"session_id":"a"}`}, {"", "agent:main:local:dm:2",
		`{"session_id":"b"}`}, {"telegram", "agent:work:telegram:dm:3", `{"mode":"on"}`}} {
		if err := st.SetRoute(ctx, route[0], route[1], route[2]); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := a.RoutingRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, len(rows))
	for i, row := range rows {
		keys[i] = row.Scope + "|" + row.Key
		if row.Updated.Before(before) || row.Updated.After(time.Now().Add(time.Second)) {
			t.Fatalf("the row %s|%s was updated at %v", row.Scope, row.Key, row.Updated)
		}
	}
	want := []string{"|agent:main:local:dm:2", "telegram|agent:main:telegram:dm:1", "telegram|agent:work:telegram:dm:3"}
	if !slices.Equal(keys, want) || rows[1].Entry != `{"session_id":"a"}` {
		t.Fatalf("the routing rows are %+v, want %v", rows, want)
	}
	row, ok, err := a.RoutingRow(ctx, "telegram", []string{"agent:none:x", "agent:work:telegram:dm:3", "agent:main:telegram:dm:1"})
	if err != nil || !ok || row.Key != "agent:work:telegram:dm:3" || row.Entry != `{"mode":"on"}` {
		t.Fatalf("RoutingRow = %+v, %v, %v, want the first key with a row", row, ok, err)
	}
	if row, ok, err := a.RoutingRow(ctx, "said", []string{"agent:main:telegram:dm:1"}); err != nil || ok {
		t.Fatalf("RoutingRow of a key with no row in the scope = %+v, %v, %v", row, ok, err)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('gone', ?, 0)`, now())
	added, err := a.AddRoutingRows(ctx, []sessions.RoutingRow{
		{Scope: "telegram", Key: "agent:main:telegram:dm:1", Entry: `{"session_id":"z"}`},
		{Scope: "telegram", Key: "agent:home:telegram:dm:5", Entry: `{"session_id":"c"}`, Updated: time.Unix(1234, 0)},
		{Scope: "telegram", Key: "", Entry: `{}`},
		{Scope: "telegram", Key: "agent:home:telegram:dm:6", Entry: `{"session_id":"gone"}`},
	})
	if err != nil || added != 1 {
		t.Fatalf("AddRoutingRows added %d, %v, want the one missing row", added, err)
	}
	if entry := fencedText(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = ?`,
		"agent:main:telegram:dm:1"); entry != `{"session_id":"a"}` {
		t.Fatalf("the row the store had became %s", entry)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ? AND updated_at = 1234`, "agent:home:telegram:dm:5"); n != 1 {
		t.Fatal("the added row did not keep its own time")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?`, "agent:home:telegram:dm:6"); n != 0 {
		t.Fatal("a route naming a retired session was added")
	}
	_, err = a.AddRoutingRows(ctx, []sessions.RoutingRow{{Scope: "telegram", Key: "agent:home:telegram:dm:7", Entry: `{"session_id":"d"}`},
		{Scope: "telegram", Key: "agent:home:telegram:dm:8", Entry: `{not json`}})
	refusedWith(t, err, fault.ReasonInvalidParams, "an entry that is not JSON")
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?`, "agent:home:telegram:dm:7"); n != 0 {
		t.Fatal("a refused add wrote a row")
	}
	dropped, err := a.DropRoutingRows(ctx, []sessions.RoutingRow{{Scope: "telegram", Key: "agent:main:telegram:dm:1"},
		{Scope: "telegram", Key: "agent:none:x"}, {Scope: "", Key: "agent:main:local:dm:2"}})
	if err != nil || dropped != 2 {
		t.Fatalf("DropRoutingRows dropped %d, %v, want 2", dropped, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing`); n != 2 {
		t.Fatalf("%d routing rows are left, want the two the drop did not name", n)
	}
}

// MessageRows counts every message row of a session, inactive ones too, and ChatProfiles names the profiles whose chat keys the sessions
// of the chat on the app carry, leaving out a key in no profile namespace, another app and another chat (upstream count_messages_all and
// key_profiles_for_chat)
func TestMessageRowsAndChatProfiles(t *testing.T) {
	st, _ := crossingStore(t)
	ctx := t.Context()
	a := admin{st}
	crossingSession(t, st, "a1", "default", 1, "agent:main:telegram:dm:7", "", &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "hi"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "again"})
	fencedExec(t, st, `UPDATE messages SET active = 0 WHERE id = (SELECT MIN(id) FROM messages WHERE session_id = 'a1')`)
	crossingSession(t, st, "a2", "work", 2, "agent:work:telegram:dm:7", "")
	crossingSession(t, st, "a3", "home", 3, "room_7", "")
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "a4", Profile: "home", Source: "discord", Peer: &sessionsv1.Peer{
		SessionKey: "agent:home:discord:dm:7", ChatId: "7"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "a5", Profile: "home", Source: "telegram", Peer: &sessionsv1.Peer{
		SessionKey: "agent:home:telegram:dm:8", ChatId: "8"}}); err != nil {
		t.Fatal(err)
	}
	if n, err := a.MessageRows(ctx, "a1"); err != nil || n != 2 {
		t.Fatalf("MessageRows = %d, %v, want both rows", n, err)
	}
	if n, err := a.MessageRows(ctx, "missing"); err != nil || n != 0 {
		t.Fatalf("MessageRows of a session the store does not have = %d, %v", n, err)
	}
	if found, err := a.ChatProfiles(ctx, "telegram", "7"); err != nil || !slices.Equal(found, []string{"default", "work"}) {
		t.Fatalf("ChatProfiles = %v, %v, want default and work", found, err)
	}
}

// Relabel moves a session whose chat key lies in another profile's namespace to that profile, with the subagent conversation below it,
// renumbering a title the profile holds and carrying the route into the session into the profile's namespace. A session whose key names
// its own profile, no profile namespace or a profile that does not exist stays, and a second relabel changes nothing (upstream
// relabel_sessions_to_key_profile)
func TestRelabelMovesToTheKeyProfile(t *testing.T) {
	st, _ := crossingStore(t)
	ctx := t.Context()
	a := admin{st}
	crossingSession(t, st, "w-notes", "work", 1, "", "")
	crossingSession(t, st, "m-key", "default", 2, "agent:work:telegram:dm:2", "")
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "m-sub", Profile: "default", Source: "subagent", Relation: sessions.RelationSubagent,
		ParentId: "m-key"}); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `UPDATE sessions SET title = 'Notes' WHERE id IN ('w-notes', 'm-key')`)
	crossingRoute(t, st, "telegram", "agent:main:telegram:dm:2", "m-key")
	crossingSession(t, st, "z-ghost", "default", 3, "agent:ghost:telegram:dm:5", "")
	crossingSession(t, st, "r-fine", "default", 4, "agent:main:telegram:dm:1", "")
	crossingSession(t, st, "k-other", "default", 5, "room_abc", "")
	n, err := a.Relabel(ctx, []string{"m-key", "z-ghost", "r-fine", "k-other", "missing", "", "m-key"})
	if err != nil || n != 2 {
		t.Fatalf("Relabel changed %d, %v, want the session and its subagent session", n, err)
	}
	for id, want := range map[string]string{"m-key": "work", "m-sub": "work", "z-ghost": "default", "r-fine": "default", "k-other": "default"} {
		if got := fencedText(t, st, `SELECT profile FROM sessions WHERE id = ?`, id); got != want {
			t.Fatalf("%s is on %s, want %s", id, got, want)
		}
	}
	if title := fencedText(t, st, `SELECT title FROM sessions WHERE id = 'm-key'`); title != "Notes #2" {
		t.Fatalf("the relabelled session is titled %q, want the next free number", title)
	}
	route := storedObject(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = ?`, "agent:work:telegram:dm:2")
	if route["profile"] != "work" || route["session_key"] != "agent:work:telegram:dm:2" || route["session_id"] != "m-key" || route["sent"] != 12.0 {
		t.Fatalf("the route into the relabelled session reads %v", route)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?`, "agent:main:telegram:dm:2"); n != 0 {
		t.Fatal("the route stayed in the namespace of the profile the session left")
	}
	if n, err := a.Relabel(ctx, []string{"m-key", "m-sub"}); err != nil || n != 0 {
		t.Fatalf("a second relabel changed %d, %v", n, err)
	}
	crossed, err := a.Crossed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range slices.Concat(crossed.Parents, crossed.Routed, crossed.Mislabelled) {
		if c.Session != "z-ghost" {
			t.Fatalf("after the relabel %s still crosses: %+v", c.Session, c)
		}
	}
}

// Sever detaches a session from a parent in another profile and moves its revision forward, keeping its relation and its profile. A
// session whose parent is in its own profile, also one whose parent came back to its profile since, stays as it is, and a second sever
// changes nothing (upstream sever_crossed_parents)
func TestSeverDetachesOnlyWhileTheParentIsElsewhere(t *testing.T) {
	st, _ := crossingStore(t)
	ctx := t.Context()
	a := admin{st}
	crossingSession(t, st, "p-work", "work", 1, "", "")
	crossingSession(t, st, "c-cross", "default", 2, "", "p-work")
	crossingSession(t, st, "d-same", "work", 3, "", "p-work")
	crossingSession(t, st, "q-back", "work", 4, "", "")
	crossingSession(t, st, "e-was", "default", 5, "", "q-back")
	fencedExec(t, st, `UPDATE sessions SET profile = 'default' WHERE id = 'q-back'`)
	revision := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = 'c-cross'`)
	n, err := a.Sever(ctx, []string{"c-cross", "d-same", "e-was", "missing", ""})
	if err != nil || n != 1 {
		t.Fatalf("Sever detached %d, %v, want the one crossed session", n, err)
	}
	row := `SELECT COALESCE(parent_session_id, '') || '|' || relation || '|' || profile FROM sessions WHERE id = ?`
	if got := fencedText(t, st, row, "c-cross"); got != "|branch|default" {
		t.Fatalf("the severed session reads %s", got)
	}
	if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = 'c-cross'`); got == revision {
		t.Fatalf("the severed session kept the revision %s", got)
	}
	for id, want := range map[string]string{"d-same": "p-work|branch|work", "e-was": "q-back|branch|default"} {
		if got := fencedText(t, st, row, id); got != want {
			t.Fatalf("%s reads %s, want %s", id, got, want)
		}
	}
	if n, err := a.Sever(ctx, []string{"c-cross"}); err != nil || n != 0 {
		t.Fatalf("a second sever detached %d, %v", n, err)
	}
}
