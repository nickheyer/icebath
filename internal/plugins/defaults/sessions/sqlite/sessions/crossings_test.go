package sessions

import (
	"encoding/json"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// crossingStore opens a store with profiles default, work, and home without creating the database file yet.
func crossingStore(t *testing.T) (*store, string) {
	t.Helper()
	dir := t.TempDir()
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
	// The store writes without waiting for the disk, as openTestStore's does.
	if err := cfg.Set(sqliteconfig.Synchronous, "OFF"); err != nil {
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

// crossingSession creates a Telegram session at the given relative timestamp with optional key, parent, and messages.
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

// crossingRoute stores a gateway routing entry for key in scope pointing to session.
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

// storedObject reads a JSON object from the database query.
func storedObject(t *testing.T, st *store, query string, args ...any) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal([]byte(fencedText(t, st, query, args...)), &object); err != nil {
		t.Fatalf("%s %v is not a JSON object: %v", query, args, err)
	}
	return object
}

// Verify that KeyProfile and rehomed parse and rewrite agent chat namespaces accurately.
func TestKeyProfileReadsTheChatNamespace(t *testing.T) {
	t.Parallel()
	for key, want := range map[string]string{"agent:main:telegram:dm:1": "default", "agent:main~:telegram:dm:1": "main",
		"agent:work:telegram:dm:1": "work", "agent:work:": "work", "agent:default:x": "default"} {
		if got, ok := KeyProfile(key); !ok || got != want {
			t.Fatalf("KeyProfile(%q) = %q, %v, want %q", key, got, ok, want)
		}
	}
	for _, key := range []string{"", "agent:work", "agent::x", "room_abc", "Agent:work:x", "agents:work:x"} {
		if got, ok := KeyProfile(key); ok {
			t.Fatalf("KeyProfile(%q) = %q, want empty profile", key, got)
		}
	}
	for _, profile := range []string{"default", "main", "work"} {
		key := sessions.ChatKey(profile, "telegram", "dm", "1")
		if got, ok := KeyProfile(key); !ok || got != profile {
			t.Fatalf("KeyProfile(%q) = %q, %v (reversing ChatKey for %s)", key, got, ok, profile)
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
		t.Fatalf("non-namespace key was rehomed to %q, %v", got, ok)
	}
}

// Verify that Crossed classifies crossed parents, incoming routes, and mislabelled keys with message and ledger flags.
func TestCrossedListsEachKind(t *testing.T) {
	t.Parallel()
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
	crossingRoute(t, st, "chat", "agent:work:telegram:dm:4", "y-both")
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
		t.Fatalf("crossed parents = %+v, want %+v", got.Parents, parents)
	}
	routed := []sessions.Crossing{
		{Session: "x-routed", Profile: "default", Key: "agent:main:telegram:dm:3", KeyProfile: "work", Messages: 2},
		{Session: "y-both", Profile: "home", Key: "agent:work:telegram:dm:4", KeyProfile: "default"},
		{Session: "y-both", Profile: "home", Key: "agent:work:telegram:dm:4", KeyProfile: "work"},
	}
	if !slices.Equal(got.Routed, routed) {
		t.Fatalf("routed crossings = %+v, want %+v", got.Routed, routed)
	}
	mislabelled := []sessions.Crossing{
		{Session: "m-key", Profile: "default", Key: "agent:work:telegram:dm:2", KeyProfile: "work", Ledgered: true},
		{Session: "z-ghost", Profile: "default", Key: "agent:ghost:telegram:dm:5", KeyProfile: "ghost", Ledgered: true},
	}
	if !slices.Equal(got.Mislabelled, mislabelled) {
		t.Fatalf("mislabelled sessions = %+v, want %+v", got.Mislabelled, mislabelled)
	}
}

// Verify admin crossing operations return empty results without creating a missing database file.
func TestProfileRepairReadsNothingWithoutAFile(t *testing.T) {
	t.Parallel()
	st, path := crossingStore(t)
	ctx := t.Context()
	a := admin{st}
	if got, err := a.Crossed(ctx); err != nil || len(got.Parents)+len(got.Routed)+len(got.Mislabelled) != 0 {
		t.Fatalf("Crossed on missing db = %+v, %v", got, err)
	}
	if rows, err := a.RoutingRows(ctx); err != nil || len(rows) != 0 {
		t.Fatalf("RoutingRows on missing db = %v, %v", rows, err)
	}
	if row, ok, err := a.RoutingRow(ctx, "telegram", []string{"agent:main:telegram:dm:1"}); err != nil || ok {
		t.Fatalf("RoutingRow on missing db = %+v, %v, %v", row, ok, err)
	}
	if n, err := a.MessageRows(ctx, "x"); err != nil || n != 0 {
		t.Fatalf("MessageRows on missing db = %d, %v", n, err)
	}
	if found, err := a.ChatProfiles(ctx, "telegram", "1"); err != nil || len(found) != 0 {
		t.Fatalf("ChatProfiles on missing db = %v, %v", found, err)
	}
	if n, err := a.Relabel(ctx, []string{"x"}); err != nil || n != 0 {
		t.Fatalf("Relabel on missing db = %d, %v", n, err)
	}
	if n, err := a.Sever(ctx, []string{"x"}); err != nil || n != 0 {
		t.Fatalf("Sever on missing db = %d, %v", n, err)
	}
	if n, err := a.DropRoutingRows(ctx, []sessions.RoutingRow{{Scope: "telegram", Key: "agent:main:telegram:dm:1"}}); err != nil || n != 0 {
		t.Fatalf("DropRoutingRows on missing db = %d, %v", n, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("profile repair created %s: %v", path, err)
	}
}

// Verify RoutingRows, RoutingRow, AddRoutingRows, and DropRoutingRows CRUD behavior.
func TestRoutingRowsReadAddAndDrop(t *testing.T) {
	t.Parallel()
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
			t.Fatalf("row %s|%s updated at %v", row.Scope, row.Key, row.Updated)
		}
	}
	want := []string{"|agent:main:local:dm:2", "telegram|agent:main:telegram:dm:1", "telegram|agent:work:telegram:dm:3"}
	if !slices.Equal(keys, want) || rows[1].Entry != `{"session_id":"a"}` {
		t.Fatalf("routing rows = %+v, want %v", rows, want)
	}
	row, ok, err := a.RoutingRow(ctx, "telegram", []string{"agent:absent:x", "agent:work:telegram:dm:3", "agent:main:telegram:dm:1"})
	if err != nil || !ok || row.Key != "agent:work:telegram:dm:3" || row.Entry != `{"mode":"on"}` {
		t.Fatalf("RoutingRow = %+v, %v, %v, want first matching key", row, ok, err)
	}
	if row, ok, err := a.RoutingRow(ctx, "chat", []string{"agent:main:telegram:dm:1"}); err != nil || ok {
		t.Fatalf("RoutingRow for absent key = %+v, %v, %v", row, ok, err)
	}
	fencedExec(t, st, `INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES ('gone', ?, 0)`, now())
	added, err := a.AddRoutingRows(ctx, []sessions.RoutingRow{
		{Scope: "telegram", Key: "agent:main:telegram:dm:1", Entry: `{"session_id":"z"}`},
		{Scope: "telegram", Key: "agent:home:telegram:dm:5", Entry: `{"session_id":"c"}`, Updated: time.Unix(1234, 0)},
		{Scope: "telegram", Key: "", Entry: `{}`},
		{Scope: "telegram", Key: "agent:home:telegram:dm:6", Entry: `{"session_id":"gone"}`},
	})
	if err != nil || added != 1 {
		t.Fatalf("AddRoutingRows added %d, %v, want 1", added, err)
	}
	if entry := fencedText(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = ?`,
		"agent:main:telegram:dm:1"); entry != `{"session_id":"a"}` {
		t.Fatalf("existing row overwritten: %s", entry)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ? AND updated_at = 1234`, "agent:home:telegram:dm:5"); n != 1 {
		t.Fatal("added row did not preserve its timestamp")
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?`, "agent:home:telegram:dm:6"); n != 0 {
		t.Fatal("route targeting retired session was inserted")
	}
	_, err = a.AddRoutingRows(ctx, []sessions.RoutingRow{{Scope: "telegram", Key: "agent:home:telegram:dm:7", Entry: `{"session_id":"d"}`},
		{Scope: "telegram", Key: "agent:home:telegram:dm:8", Entry: `{not json`}})
	refusedWith(t, err, fault.ReasonInvalidParams, "invalid JSON entry")
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?`, "agent:home:telegram:dm:7"); n != 0 {
		t.Fatal("refused AddRoutingRows persisted a row")
	}
	dropped, err := a.DropRoutingRows(ctx, []sessions.RoutingRow{{Scope: "telegram", Key: "agent:main:telegram:dm:1"},
		{Scope: "telegram", Key: "agent:absent:x"}, {Scope: "", Key: "agent:main:local:dm:2"}})
	if err != nil || dropped != 2 {
		t.Fatalf("DropRoutingRows dropped %d, %v, want 2", dropped, err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing`); n != 2 {
		t.Fatalf("%d routing rows remain, want 2", n)
	}
}

// Verify that MessageRows counts all message rows and ChatProfiles extracts profiles for the given platform and chat.
func TestMessageRowsAndChatProfiles(t *testing.T) {
	t.Parallel()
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
		t.Fatalf("MessageRows = %d, %v, want 2", n, err)
	}
	if n, err := a.MessageRows(ctx, "missing"); err != nil || n != 0 {
		t.Fatalf("MessageRows(missing) = %d, %v", n, err)
	}
	if found, err := a.ChatProfiles(ctx, "telegram", "7"); err != nil || !slices.Equal(found, []string{"default", "work"}) {
		t.Fatalf("ChatProfiles = %v, %v, want default and work", found, err)
	}
}

// Verify that Relabel moves sessions and descendants to their key's profile, renumbering titles and rehoming routes.
func TestRelabelMovesToTheKeyProfile(t *testing.T) {
	t.Parallel()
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
		t.Fatalf("Relabel changed %d, %v, want 2", n, err)
	}
	for id, want := range map[string]string{"m-key": "work", "m-sub": "work", "z-ghost": "default", "r-fine": "default", "k-other": "default"} {
		if got := fencedText(t, st, `SELECT profile FROM sessions WHERE id = ?`, id); got != want {
			t.Fatalf("%s is on %s, want %s", id, got, want)
		}
	}
	if title := fencedText(t, st, `SELECT title FROM sessions WHERE id = 'm-key'`); title != "Notes #2" {
		t.Fatalf("relabelled title = %q, want Notes #2", title)
	}
	route := storedObject(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = ?`, "agent:work:telegram:dm:2")
	if route["profile"] != "work" || route["session_key"] != "agent:work:telegram:dm:2" || route["session_id"] != "m-key" || route["sent"] != 12.0 {
		t.Fatalf("rehomed route = %v", route)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_routing WHERE session_key = ?`, "agent:main:telegram:dm:2"); n != 0 {
		t.Fatal("old route stayed in previous profile namespace")
	}
	if n, err := a.Relabel(ctx, []string{"m-key", "m-sub"}); err != nil || n != 0 {
		t.Fatalf("second Relabel changed %d, %v", n, err)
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

// Verify that Sever detaches only sessions if their parent currently belongs to another profile.
func TestSeverDetachesOnlyWhileTheParentIsElsewhere(t *testing.T) {
	t.Parallel()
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
		t.Fatalf("Sever detached %d, %v, want 1", n, err)
	}
	row := `SELECT COALESCE(parent_session_id, '') || '|' || relation || '|' || profile FROM sessions WHERE id = ?`
	if got := fencedText(t, st, row, "c-cross"); got != "|branch|default" {
		t.Fatalf("severed session = %s", got)
	}
	if got := fencedText(t, st, `SELECT runtime_revision FROM sessions WHERE id = 'c-cross'`); got == revision {
		t.Fatalf("severed session did not bump runtime_revision %s", got)
	}
	for id, want := range map[string]string{"d-same": "p-work|branch|work", "e-was": "q-back|branch|default"} {
		if got := fencedText(t, st, row, id); got != want {
			t.Fatalf("%s = %s, want %s", id, got, want)
		}
	}
	if n, err := a.Sever(ctx, []string{"c-cross"}); err != nil || n != 0 {
		t.Fatalf("second Sever detached %d, %v", n, err)
	}
}
