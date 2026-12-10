package sessions

import (
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// beside keeps a file and a folder for each session in a folder on the session profile, the way a plugin that leaves files beside the
// store declares them
type beside struct{}

func (beside) Stores() map[string]sessions.Store { return nil }

func (beside) Leaves(cfg *config.Config) []sessions.Artifacts {
	return []sessions.Artifacts{{Dir: besideIn(cfg, cfg.Profile()), Files: []sessions.Filename{{After: ".jsonl"}},
		Folders: []sessions.Filename{{}}}}
}

// besideIn returns the folder with the files that beside declares on the profile
func besideIn(cfg *config.Config, profile string) string {
	return filepath.Join(cfg.ProfileDir(profile), "beside")
}

// TestMoveCarriesSessionFiles checks that a move between profiles takes the file and the folder that a registrant declares for every
// moved session to the new profile, from the profile that each session was on, that a session the move leaves alone keeps its files,
// and that a later delete in the new profile removes the files that came along
func TestMoveCarriesSessionFiles(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	ctx := t.Context()
	create := func(profile, parent string) string {
		t.Helper()
		session := &sessionsv1.Session{Profile: profile, Source: "app"}
		if parent != "" {
			session.Relation, session.ParentId = sessions.RelationSubagent, parent
		}
		made, err := st.Create(ctx, session)
		if err != nil {
			t.Fatal(err)
		}
		return made.GetId()
	}
	// seed writes the session file and a tree file in the session folder on the profile
	seed := func(profile, id string) {
		t.Helper()
		dir := besideIn(st.config, profile)
		if err := os.MkdirAll(filepath.Join(dir, id), 0o700); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{id + ".jsonl": "lines for " + id, filepath.Join(id, "tree.json"): "tree for " + id} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	// kept fails unless the session file and the tree file are on the profile with their own text, or on no profile when profile is empty
	kept := func(id, profile string) {
		t.Helper()
		for _, on := range []string{"default", "home", "work"} {
			for name, text := range map[string]string{id + ".jsonl": "lines for " + id, filepath.Join(id, "tree.json"): "tree for " + id} {
				data, err := os.ReadFile(filepath.Join(besideIn(st.config, on), name))
				switch {
				case on == profile && (err != nil || string(data) != text):
					t.Fatalf("%s on %s has %q and %v, want %q", name, on, data, err, text)
				case on != profile && !os.IsNotExist(err):
					t.Fatalf("%s is still on %s: %v", name, on, err)
				}
			}
		}
	}
	parent := create("default", "")
	child := create("default", parent)
	// A subagent session on another profile than its parent moves from that profile
	stray := create("home", parent)
	other := create("default", "")
	for id, profile := range map[string]string{parent: "default", child: "default", stray: "home", other: "default"} {
		seed(profile, id)
	}
	if err := st.Move(ctx, parent, "work"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{parent, child, stray} {
		if session, err := st.Get(ctx, id); err != nil || session.GetProfile() != "work" {
			t.Fatalf("the moved session %s is on %q: %v", id, session.GetProfile(), err)
		}
		kept(id, "work")
	}
	kept(other, "default")
	// A move to the profile that the sessions are on leaves every file where it is
	if err := st.Move(ctx, parent, "work"); err != nil {
		t.Fatal(err)
	}
	kept(parent, "work")
	removed, err := st.Delete(ctx, parent)
	if err != nil || len(removed) != 3 {
		t.Fatalf("the delete removed %v: %v", removed, err)
	}
	for _, id := range []string{parent, child, stray} {
		kept(id, "")
	}
	kept(other, "default")
}

// TestMoveCarriesChatKeysAndRoutes checks that a move takes what names the moved sessions into the chat namespace of the profile they move
// to, whatever namespace each was in: their chat keys and origins, their routes in every scope, the cleanup streak of a key that nothing
// else holds, their declared conversation keys and their API and local receipts. A route or a declared key that the profile holds for
// another session wins, a streak the new key has wins, and a route outside every profile namespace stays. The topics another profile bound
// to them go, the parent links the move leaves between two profiles are detached, and the move leaves no crossing behind (defect 7.9)
func TestMoveCarriesChatKeysAndRoutes(t *testing.T) {
	t.Parallel()
	st, _ := crossingStore(t)
	ctx := t.Context()
	const key = "agent:main:telegram:dm:7"
	crossingSession(t, st, "p-root", "default", 1, "", "")
	crossingSession(t, st, "s-main", "default", 2, key, "p-root")
	fencedExec(t, st, `UPDATE sessions SET origin_json = '{"platform":"telegram","profile":"default","chat_id":"7"}' WHERE id = 's-main'`)
	if _, err := st.Create(ctx, &sessionsv1.Session{Id: "s-sub", Profile: "home", Source: "subagent", Relation: sessions.RelationSubagent,
		ParentId: "s-main", Peer: &sessionsv1.Peer{SessionKey: "agent:home:telegram:dm:9"}}); err != nil {
		t.Fatal(err)
	}
	crossingSession(t, st, "b-branch", "default", 4, "", "s-main")
	crossingSession(t, st, "t-work", "work", 5, "", "s-main")
	crossingSession(t, st, "w-chat", "work", 6, "agent:work:telegram:dm:7", "")
	crossingSession(t, st, "r-other", "default", 7, "agent:main:telegram:dm:8", "")
	crossingRoute(t, st, "telegram", key, "s-main")
	crossingRoute(t, st, "said", key, "s-main")
	crossingRoute(t, st, "said", "agent:work:telegram:dm:7", "w-chat")
	crossingRoute(t, st, "telegram", "agent:home:telegram:dm:9", "s-sub")
	crossingRoute(t, st, "", "room_7", "s-main")
	crossingRoute(t, st, "telegram", "agent:main:telegram:dm:8", "r-other")
	if err := st.SetRoute(ctx, "telegram/kept/voice", "agent:main:telegram:7", `{"mode":"on"}`); err != nil {
		t.Fatal(err)
	}
	fencedExec(t, st, `INSERT INTO gateway_hygiene_state (session_key, failure_streak) VALUES (?, 2), ('agent:home:telegram:dm:9', 1),
		('agent:work:telegram:dm:9', 4), ('agent:main:telegram:dm:8', 3)`, key)
	fencedExec(t, st, `INSERT INTO api_conversations (declared_key, session_id) VALUES ('agent:main:api:conversation:abc', 's-main'),
		('agent:main:api:conversation:def', 's-main'), ('agent:work:api:conversation:def', 'w-chat')`)
	fencedExec(t, st, `INSERT INTO api_bindings (session_id, receipt_json) VALUES ('s-main', '{"profile_id":"default","session_id":"s-main",
		"route":"agent:main:api:dm:s-main","declared_key":"agent:main:api:conversation:abc","entry":{"session_key":"agent:main:api:dm:s-main",
		"origin":{"profile":"default","chat_id":"s-main"}}}')`)
	fencedExec(t, st, `INSERT INTO session_receipts (session_id, profile, principal_id, request_id, route, target_id, entry_json, policy_json,
		created_at) VALUES ('s-main', 'default', 'local:p', 'r1', 'agent:main:local:dm:s-main', 's-main', '{"session_key":"agent:main:local:dm:s-main",
		"session_id":"s-main","origin":{"profile":"default","chat_id":"s-main"}}', '{}', 1)`)
	fencedExec(t, st, `INSERT INTO telegram_topic_bindings (profile, chat_id, thread_id, user_id, session_key, session_id, linked_at, updated_at)
		VALUES ('default', '7', '3', 'u', ?, 's-main', 1, 1), ('default', '8', '3', 'u', 'agent:main:telegram:dm:8', 'r-other', 1, 1)`, key)
	if err := st.Move(ctx, "s-main", "work"); err != nil {
		t.Fatal(err)
	}
	row := `SELECT profile || '|' || COALESCE(session_key, '') || '|' || COALESCE(parent_session_id, '') FROM sessions WHERE id = ?`
	for id, want := range map[string]string{"s-main": "work|agent:work:telegram:dm:7|", "s-sub": "work|agent:work:telegram:dm:9|s-main",
		"b-branch": "default||", "t-work": "work||s-main", "p-root": "default||", "r-other": "default|agent:main:telegram:dm:8|"} {
		if got := fencedText(t, st, row, id); got != want {
			t.Fatalf("%s reads %s after the move, want %s", id, got, want)
		}
	}
	if origin := storedObject(t, st, `SELECT origin_json FROM sessions WHERE id = 's-main'`); origin["profile"] != "work" || origin["chat_id"] != "7" {
		t.Fatalf("the origin of the moved session reads %v", origin)
	}
	routes := map[string]string{}
	listed, err := admin{st}.RoutingRows(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range listed {
		routes[r.Scope+"|"+r.Key] = routedTo(t, r.Entry)
	}
	want := map[string]string{"telegram|agent:work:telegram:dm:7": "s-main", "said|agent:work:telegram:dm:7": "w-chat",
		"telegram|agent:work:telegram:dm:9": "s-sub", "|room_7": "s-main", "telegram|agent:main:telegram:dm:8": "r-other",
		"telegram/kept/voice|agent:main:telegram:7": ""}
	if !maps.Equal(routes, want) {
		t.Fatalf("the routes after the move are %v, want %v", routes, want)
	}
	moved := storedObject(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = 'agent:work:telegram:dm:7'`)
	if moved["profile"] != "work" || moved["session_key"] != "agent:work:telegram:dm:7" || moved["sent"] != 12.0 {
		t.Fatalf("the moved route reads %v", moved)
	}
	streaks := map[string]string{}
	for _, k := range []string{key, "agent:work:telegram:dm:7", "agent:home:telegram:dm:9", "agent:work:telegram:dm:9", "agent:main:telegram:dm:8"} {
		streaks[k] = fencedText(t, st, `SELECT COALESCE((SELECT failure_streak FROM gateway_hygiene_state WHERE session_key = ?), 0)`, k)
	}
	if want := map[string]string{key: "0", "agent:work:telegram:dm:7": "2", "agent:home:telegram:dm:9": "0", "agent:work:telegram:dm:9": "4",
		"agent:main:telegram:dm:8": "3"}; !maps.Equal(streaks, want) {
		t.Fatalf("the cleanup streaks after the move are %v, want %v", streaks, want)
	}
	declared := fencedText(t, st, `SELECT group_concat(declared_key || '=' || session_id, ' ') FROM (SELECT * FROM api_conversations
		ORDER BY declared_key)`)
	if declared != "agent:work:api:conversation:abc=s-main agent:work:api:conversation:def=w-chat" {
		t.Fatalf("the declared conversation keys after the move are %s", declared)
	}
	receipt := storedObject(t, st, `SELECT receipt_json FROM api_bindings WHERE session_id = 's-main'`)
	entry, _ := receipt["entry"].(map[string]any)
	origin, _ := entry["origin"].(map[string]any)
	if receipt["profile_id"] != "work" || receipt["route"] != "agent:work:api:dm:s-main" || receipt["declared_key"] != "agent:work:api:conversation:abc" ||
		entry["session_key"] != "agent:work:api:dm:s-main" || origin["profile"] != "work" {
		t.Fatalf("the API receipt after the move reads %v", receipt)
	}
	if got := fencedText(t, st, `SELECT profile || '|' || route FROM session_receipts WHERE session_id = 's-main'`); got != "default|agent:work:local:dm:s-main" {
		t.Fatalf("the local receipt after the move reads %s, want its own profile and the moved route", got)
	}
	local := storedObject(t, st, `SELECT entry_json FROM session_receipts WHERE session_id = 's-main'`)
	if localOrigin, _ := local["origin"].(map[string]any); local["session_key"] != "agent:work:local:dm:s-main" || localOrigin["profile"] != "work" {
		t.Fatalf("the entry of the local receipt after the move reads %v", local)
	}
	if topics := fencedText(t, st, `SELECT group_concat(session_id) FROM telegram_topic_bindings`); topics != "r-other" {
		t.Fatalf("the topics left after the move are bound to %s, want only the session that stayed", topics)
	}
	crossed, err := admin{st}.Crossed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if all := slices.Concat(crossed.Parents, crossed.Routed, crossed.Mislabelled); len(all) != 0 {
		t.Fatalf("the move left crossings behind: %+v", all)
	}
}

// TestMoveToItsOwnProfileBringsTheKeyHome checks that a move to the profile a session is on keeps it there and brings its chat key, the
// route into it and the cleanup streak of its chat from the namespace of a profile that does not exist into its own
func TestMoveToItsOwnProfileBringsTheKeyHome(t *testing.T) {
	t.Parallel()
	st, _ := crossingStore(t)
	ctx := t.Context()
	const stray = "agent:ghost:telegram:dm:1"
	crossingSession(t, st, "g-sess", "default", 1, stray, "")
	crossingRoute(t, st, "telegram", stray, "g-sess")
	fencedExec(t, st, `INSERT INTO gateway_hygiene_state (session_key, failure_streak) VALUES (?, 5)`, stray)
	before, err := admin{st}.Crossed(ctx)
	if err != nil || len(before.Routed) != 1 || before.Routed[0].KeyProfile != "ghost" {
		t.Fatalf("the stray route is found as %+v, %v", before, err)
	}
	if err := st.Move(ctx, "g-sess", "default"); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT profile || '|' || session_key FROM sessions WHERE id = 'g-sess'`); got != "default|agent:main:telegram:dm:1" {
		t.Fatalf("the session reads %s after the move", got)
	}
	route := storedObject(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = 'agent:main:telegram:dm:1'`)
	if route["profile"] != "default" || route["session_id"] != "g-sess" {
		t.Fatalf("the route into the session reads %v", route)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_hygiene_state WHERE session_key = 'agent:main:telegram:dm:1' AND failure_streak = 5`); n != 1 {
		t.Fatal("the cleanup streak did not follow the chat key")
	}
	after, err := admin{st}.Crossed(ctx)
	if err != nil || len(slices.Concat(after.Parents, after.Routed, after.Mislabelled)) != 0 {
		t.Fatalf("the move left %+v, %v", after, err)
	}
}

// routedTo returns the session that a stored routing entry names, empty when it names none
func routedTo(t *testing.T, entry string) string {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(entry), &fields); err != nil {
		t.Fatalf("the routing entry %s does not read: %v", entry, err)
	}
	session, _ := fields[sessions.RouteSessionField].(string)
	return session
}

// besideSession creates a session on the profile, a subagent of parent when parent is not empty, and returns its id
func besideSession(t *testing.T, st *store, profile, parent string) string {
	t.Helper()
	session := &sessionsv1.Session{Profile: profile, Source: "app"}
	if parent != "" {
		session.Relation, session.ParentId = sessions.RelationSubagent, parent
	}
	made, err := st.Create(t.Context(), session)
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// seedBeside writes the session file and a tree file in the session folder that beside declares on the profile
func seedBeside(t *testing.T, st *store, profile, id string) {
	t.Helper()
	dir := besideIn(st.config, profile)
	if err := os.MkdirAll(filepath.Join(dir, id), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{id + ".jsonl", filepath.Join(id, "tree.json")} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("kept for "+id), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// keptBeside fails unless the session file and the tree file that seedBeside wrote are on the profile and on no other of the profiles,
// or on none of them when profile is empty
func keptBeside(t *testing.T, st *store, id, profile string, profiles ...string) {
	t.Helper()
	for _, on := range profiles {
		for _, name := range []string{id + ".jsonl", filepath.Join(id, "tree.json")} {
			_, err := os.Stat(filepath.Join(besideIn(st.config, on), name))
			switch {
			case on == profile && err != nil:
				t.Fatalf("%s is not on %s: %v", name, on, err)
			case on != profile && !os.IsNotExist(err):
				t.Fatalf("%s is still on %s: %v", name, on, err)
			}
		}
	}
}

// joinConversation makes the session tip the continuation of the session older, in the conversation of older
func joinConversation(t *testing.T, st *store, older, tip string) {
	t.Helper()
	fencedExec(t, st, `UPDATE sessions SET conversation_id = (SELECT conversation_id FROM sessions WHERE id = ?), parent_session_id = ?,
		relation = ? WHERE id = ?`, older, older, sessions.RelationContinuation, tip)
}

// TestDeleteRemovesFilesOnEachProfile checks that a delete removes the files of each removed session from the profile that the session is
// on as the rows go, so a subagent that sits on another profile than its parent loses its files there too
func TestDeleteRemovesFilesOnEachProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	root := besideSession(t, st, "default", "")
	sub := besideSession(t, st, "default", root)
	other := besideSession(t, st, "work", "")
	fencedExec(t, st, `UPDATE sessions SET profile = 'work' WHERE id = ?`, sub)
	seedBeside(t, st, "default", root)
	seedBeside(t, st, "work", sub)
	seedBeside(t, st, "work", other)
	removed, err := st.Delete(t.Context(), root)
	if err != nil || len(removed) != 2 {
		t.Fatalf("the delete removed %v: %v", removed, err)
	}
	keptBeside(t, st, root, "", "default", "work")
	keptBeside(t, st, sub, "", "default", "work")
	keptBeside(t, st, other, "work", "default", "work")
}

// TestDeleteAndPruneThatRemoveNothingKeepFiles checks that a delete of a session the store does not have and a prune that selects no
// session remove no file beside the store, because the files go for exactly the sessions that a delete or a prune removed
func TestDeleteAndPruneThatRemoveNothingKeepFiles(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	stays := besideSession(t, st, "default", "")
	const absent = "20260102_030405_abcdef"
	seedBeside(t, st, "default", stays)
	seedBeside(t, st, "default", absent)
	if removed, err := st.Delete(t.Context(), absent); !errors.Is(err, sessions.ErrNotFound) || len(removed) != 0 {
		t.Fatalf("a delete of a session the store does not have removed %v: %v", removed, err)
	}
	out, err := st.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() - 3600))}})
	if err != nil {
		t.Fatal(err)
	}
	if out.GetDeleted() != 0 || len(out.GetSessions()) != 0 {
		t.Fatalf("the prune listed %v and deleted %d, want nothing", out.GetSessions(), out.GetDeleted())
	}
	keptBeside(t, st, stays, "default", "default")
	keptBeside(t, st, absent, "default", "default")
}

// TestPruneRemovesFilesOnEachProfile checks that a prune removes the files of every session of a pruned conversation from the profile that
// the session is on as the rows go, the older part that the listing of the prune does not hold among them
func TestPruneRemovesFilesOnEachProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	older := besideSession(t, st, "work", "")
	tip := besideSession(t, st, "default", "")
	joinConversation(t, st, older, tip)
	seedBeside(t, st, "work", older)
	seedBeside(t, st, "default", tip)
	out, err := st.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() + 3600))}})
	if err != nil {
		t.Fatal(err)
	}
	if listed := out.GetSessions(); len(listed) != 1 || listed[0].GetId() != tip || out.GetDeleted() != 2 {
		t.Fatalf("the prune listed %v and deleted %d, want the tip listed and both parts deleted", listed, out.GetDeleted())
	}
	keptBeside(t, st, older, "", "default", "work")
	keptBeside(t, st, tip, "", "default", "work")
}

// TestArchiveReadsProfilesAndKeepsProvenance checks that an archive returns every session of the conversation it hid by the profile that
// each one is on, read in its own write, that the idle sweep records that it archived only the sessions it hid and leaves a session
// archived before as it was, and that a deliberate archive clears the record of the sweep
func TestArchiveReadsProfilesAndKeepsProvenance(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	older := besideSession(t, st, "work", "")
	tip := besideSession(t, st, "default", "")
	joinConversation(t, st, older, tip)
	fencedExec(t, st, `UPDATE sessions SET archived = 1, auto_archived = 0 WHERE id = ?`, older)
	provenance := func(id string) string {
		t.Helper()
		return fencedText(t, st, `SELECT archived || '/' || auto_archived FROM sessions WHERE id = ?`, id)
	}
	hidden, err := st.archive(ctx, tip, true)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{"default": {tip}, "work": {older}}
	if !maps.EqualFunc(hidden, want, slices.Equal[[]string]) {
		t.Fatalf("the sweep hid %v, want %v", hidden, want)
	}
	if got := provenance(older); got != "1/0" {
		t.Fatalf("the sweep relabelled the session archived before as %s, want 1/0", got)
	}
	if got := provenance(tip); got != "1/1" {
		t.Fatalf("the session the sweep hid reads %s, want 1/1", got)
	}
	if _, err := st.archive(ctx, tip, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{older, tip} {
		if got := provenance(id); got != "1/0" {
			t.Fatalf("after a deliberate archive %s reads %s, want 1/0", id, got)
		}
	}
	if _, err := st.archive(ctx, "20260102_030405_abcdef", false); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("an archive of a session the store does not have gives %v", err)
	}
}

// TestClearRemovesTheProfile checks that a profile delete removes every session on the profile with its subagent records, its delegation
// ledger rows and the files that its sessions left beside the store, the set-aside messages in the folder that every profile shares among
// them, and keeps all of that for the sessions of another profile
func TestClearRemovesTheProfile(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	ctx := t.Context()
	gone := besideSession(t, st, "gone", "")
	child := besideSession(t, st, "gone", gone)
	stays := besideSession(t, st, "kept", "")
	diverts := map[string]string{}
	for id, profile := range map[string]string{gone: "gone", child: "gone", stays: "kept"} {
		seedBeside(t, st, profile, id)
		path, err := sessions.Divert(st.config.Dir(), id, &sessionsv1.Message{Text: "kept for " + id})
		if err != nil {
			t.Fatal(err)
		}
		diverts[id] = path
	}
	for _, profile := range []string{"gone", "kept"} {
		fencedExec(t, st, `INSERT INTO resumable_subagents (subagent_id, profile, state, record_json, created_at, updated_at)
			VALUES (?, ?, 'resumable', '{}', 1, 1)`, profile+"-subagent", profile)
		fencedExec(t, st, `INSERT INTO async_delegations (delegation_id, profile, origin_session, origin_ui_session_id, parent_session_id,
			origin_session_id, state, dispatched_at, updated_at, task_json) VALUES (?, ?, 'sk', 'ui', NULL, 'os', 'running', 1, 1, '{"goal":"g"}')`,
			profile+"-unit", profile)
	}
	if err := st.Clear(ctx, "gone"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{gone, child} {
		if _, err := st.Get(ctx, id); !errors.Is(err, sessions.ErrNotFound) {
			t.Fatalf("the cleared session %s reads %v", id, err)
		}
		keptBeside(t, st, id, "", "gone", "kept")
		if _, err := os.Stat(diverts[id]); !os.IsNotExist(err) {
			t.Fatalf("the set-aside messages of the cleared session %s stayed: %v", id, err)
		}
	}
	if _, err := st.Get(ctx, stays); err != nil {
		t.Fatalf("the session of another profile reads %v", err)
	}
	keptBeside(t, st, stays, "kept", "gone", "kept")
	if _, err := os.Stat(diverts[stays]); err != nil {
		t.Fatalf("the set-aside messages of the session of another profile went: %v", err)
	}
	if kept := fencedText(t, st, `SELECT group_concat(subagent_id) FROM resumable_subagents`); kept != "kept-subagent" {
		t.Fatalf("the subagent records left are %q, want those of the other profile", kept)
	}
	if kept := fencedText(t, st, `SELECT group_concat(delegation_id) FROM async_delegations`); kept != "kept-unit" {
		t.Fatalf("the delegation ledger rows left are %q, want those of the other profile", kept)
	}
}

// activityOf returns the activity description, the provenance and the activity time of the session as Get reads them
func activityOf(t *testing.T, st *store, id string) (string, string, time.Time) {
	t.Helper()
	session, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return session.GetActivity(), session.GetLastActivityProvenance(), session.GetUpdated().AsTime()
}

// storedActivity returns the activity description and provenance of the session as the row keeps them, NULL included
func storedActivity(t *testing.T, st *store, id string) (sql.NullString, sql.NullString) {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var description, provenance sql.NullString
	if err := db.QueryRowContext(t.Context(), `SELECT last_activity_description, last_activity_provenance FROM sessions WHERE id = ?`,
		id).Scan(&description, &provenance); err != nil {
		t.Fatal(err)
	}
	return description, provenance
}

// changesOf counts the rows that writes to the session left in the changes table, one for each statement that changed the session row
func changesOf(t *testing.T, st *store, id string) int {
	t.Helper()
	db, done, err := st.read(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM changes WHERE session_id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// sameMoment reports whether two times agree within the precision of the seconds that the store keeps
func sameMoment(a, b time.Time) bool {
	return a.Sub(b).Abs() < time.Millisecond
}

// madeSession creates a session on the default profile and returns its id
func madeSession(t *testing.T, st *store) string {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// TestTouchStampsForward checks the stamp rules of Touch: the bounded description, the normalized provenance and the time land together,
// a time that is not later than the last activity changes nothing and writes no change, a zero time stamps the current time, an empty id
// and a session that does not exist give no error, and a time outside the trusted window is refused with invalid_params and changes
// nothing
func TestTouchStampsForward(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := madeSession(t, st)
	if description, provenance, _ := activityOf(t, st, id); description != "" || provenance != sessions.ProvenanceUnknown {
		t.Fatalf("a new session reads the activity %q with the provenance %q, want none with unknown", description, provenance)
	}
	check := func(description, provenance string, at time.Time) {
		t.Helper()
		gotDescription, gotProvenance, gotAt := activityOf(t, st, id)
		if gotDescription != description || gotProvenance != provenance || !sameMoment(gotAt, at) {
			t.Fatalf("the activity is %q from %q at %v, want %q from %q at %v", gotDescription, gotProvenance, gotAt, description, provenance, at)
		}
		stored, storedProvenance := storedActivity(t, st, id)
		if stored.String != description || storedProvenance.String != provenance {
			t.Fatalf("the row keeps %q from %q, want %q from %q", stored.String, storedProvenance.String, description, provenance)
		}
	}
	base := time.Now().Add(-time.Hour)
	if err := st.Touch(ctx, id, base, "  reading a file ", " agent.compression\n"); err != nil {
		t.Fatal(err)
	}
	check("reading a file", sessions.ProvenanceCompression, base)
	// A stamp at the same time or earlier leaves all three as they are
	for _, at := range []time.Time{base, base.Add(-time.Minute)} {
		written := changesOf(t, st, id)
		if err := st.Touch(ctx, id, at, "older", sessions.ProvenanceCompressionTimeout); err != nil {
			t.Fatal(err)
		}
		check("reading a file", sessions.ProvenanceCompression, base)
		if changesOf(t, st, id) != written {
			t.Fatalf("a stamp at %v that did not land wrote a change", at)
		}
	}
	later := base.Add(time.Minute)
	if err := st.Touch(ctx, id, later, strings.Repeat("z", 500), "bogus"); err != nil {
		t.Fatal(err)
	}
	check(strings.Repeat("z", 117)+"...", sessions.ProvenanceUnknown, later)
	before := time.Now()
	if err := st.Touch(ctx, id, time.Time{}, "now", sessions.ProvenanceCompressionCooldown); err != nil {
		t.Fatal(err)
	}
	description, provenance, at := activityOf(t, st, id)
	if description != "now" || provenance != sessions.ProvenanceCompressionCooldown || at.Before(before.Add(-time.Millisecond)) ||
		at.After(time.Now().Add(time.Millisecond)) {
		t.Fatalf("a stamp at the current time reads %q from %q at %v, after %v", description, provenance, at, before)
	}
	for _, missing := range []string{"", "20260102_030405_abcdef"} {
		if err := st.Touch(ctx, missing, time.Time{}, "nobody", ""); err != nil {
			t.Fatalf("a stamp for %q gives %v, want no error", missing, err)
		}
	}
	for _, far := range []time.Time{time.Unix(-1, 0), time.Unix(int64(sessions.InstantCeiling)+1, 0),
		time.Date(3000, time.January, 1, 0, 0, 0, 0, time.UTC)} {
		err := st.Touch(ctx, id, far, "far", sessions.ProvenanceCompression)
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "at" {
			t.Fatalf("a stamp at %v gives %v, want an invalid_params refusal of the time", far, err)
		}
		check("now", sessions.ProvenanceCompressionCooldown, at)
	}
}

// TestClearActivityKeepsTheStamp checks that a clear empties the description and stores the unknown provenance while the activity time
// stays, that a clear of a clear activity writes nothing, that a provenance without a description is still activity to clear, and that an
// empty id and a session that does not exist give no error
func TestClearActivityKeepsTheStamp(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := madeSession(t, st)
	// clearWrites clears the activity and fails unless the clear wrote a change to the session exactly when want is true
	clearWrites := func(want bool) {
		t.Helper()
		written := changesOf(t, st, id)
		if err := st.ClearActivity(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got := changesOf(t, st, id) - written; (got > 0) != want {
			t.Fatalf("the clear wrote %d changes, want a change %v", got, want)
		}
	}
	// check fails unless the activity is clear, with the unknown provenance stored, at the time given
	check := func(at time.Time) {
		t.Helper()
		description, provenance, gotAt := activityOf(t, st, id)
		stored, storedProvenance := storedActivity(t, st, id)
		if description != "" || provenance != sessions.ProvenanceUnknown || !sameMoment(gotAt, at) || stored.String != "" ||
			storedProvenance.String != sessions.ProvenanceUnknown {
			t.Fatalf("after a clear the activity is %q from %q at %v and the row keeps %q from %q, want none from unknown at %v", description,
				provenance, gotAt, stored.String, storedProvenance.String, at)
		}
	}
	// A new session has no activity, so its clear writes nothing
	clearWrites(false)
	base := time.Now().Add(-time.Hour)
	if err := st.Touch(ctx, id, base, "compressing", sessions.ProvenanceCompression); err != nil {
		t.Fatal(err)
	}
	clearWrites(true)
	check(base)
	clearWrites(false)
	check(base)
	// A provenance alone is activity to clear
	later := base.Add(time.Minute)
	if err := st.Touch(ctx, id, later, " ", sessions.ProvenanceCompressionTurnhold); err != nil {
		t.Fatal(err)
	}
	if description, provenance, _ := activityOf(t, st, id); description != "" || provenance != sessions.ProvenanceCompressionTurnhold {
		t.Fatalf("a stamp of a blank text reads %q from %q", description, provenance)
	}
	clearWrites(true)
	check(later)
	// The clear inside a write leaves a clear session as it is, also when the provenance was never stored
	other := madeSession(t, st)
	if err := st.write(ctx, func(tx *sql.Tx) error {
		for _, session := range []string{id, other} {
			if cleared, err := clearActivity(ctx, tx, session); err != nil || cleared {
				t.Errorf("clearing the clear session %s changed it %v: %v", session, cleared, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, provenance := storedActivity(t, st, other); provenance.Valid {
		t.Fatalf("a clear of a session that no stamp reached stored the provenance %q", provenance.String)
	}
	for _, missing := range []string{"", "20260102_030405_abcdef"} {
		if err := st.ClearActivity(ctx, missing); err != nil {
			t.Fatalf("a clear for %q gives %v, want no error", missing, err)
		}
	}
}

// TestUnknownStampFollowsTheRules checks that a stamp with the unknown provenance at the current time lands bounded in place of the
// provenance an earlier stamp left, and that a clear after it keeps its time
func TestUnknownStampFollowsTheRules(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := madeSession(t, st)
	if err := st.Touch(ctx, id, time.Now().Add(-time.Hour), "compressing", sessions.ProvenanceCompression); err != nil {
		t.Fatal(err)
	}
	text := " " + strings.Repeat("w", 130)
	before := time.Now()
	if err := st.Touch(ctx, id, time.Time{}, text, sessions.ProvenanceUnknown); err != nil {
		t.Fatal(err)
	}
	description, provenance, at := activityOf(t, st, id)
	if description != strings.Repeat("w", 117)+"..." || provenance != sessions.ProvenanceUnknown || at.Before(before.Add(-time.Millisecond)) {
		t.Fatalf("a change of the activity reads %q from %q at %v, after %v", description, provenance, at, before)
	}
	if err := st.ClearActivity(ctx, id); err != nil {
		t.Fatal(err)
	}
	cleared, clearedProvenance, clearedAt := activityOf(t, st, id)
	if cleared != "" || clearedProvenance != sessions.ProvenanceUnknown || !sameMoment(clearedAt, at) {
		t.Fatalf("a change that clears the activity reads %q from %q at %v, want none from unknown at %v", cleared, clearedProvenance,
			clearedAt, at)
	}
}

// TestProvenanceReadsAsVocabulary checks that every read of a session gives a provenance from the vocabulary: a stored member as it is,
// and a stored source outside the vocabulary as unknown, through Get and through Sessions
func TestProvenanceReadsAsVocabulary(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := madeSession(t, st)
	for stored, want := range map[string]string{
		sessions.ProvenanceCompressionTurnhold: sessions.ProvenanceCompressionTurnhold,
		"bogus":                                sessions.ProvenanceUnknown,
		"":                                     sessions.ProvenanceUnknown,
	} {
		if err := st.write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE sessions SET last_activity_provenance = ? WHERE id = ?`, stored, id)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if _, provenance, _ := activityOf(t, st, id); provenance != want {
			t.Errorf("Get reads the stored provenance %q as %q, want %q", stored, provenance, want)
		}
		listed, err := st.Sessions(ctx, []string{id})
		if err != nil || len(listed) != 1 || listed[0].GetLastActivityProvenance() != want {
			t.Errorf("Sessions reads the stored provenance %q as %v: %v, want %q", stored, listed, err, want)
		}
	}
}

// A mark can't ask for read and unread at once; unread sets the watermark 0 on the whole conversation, which reads before every activity,
// and read moves it to now; a deliberate archive retires the Bot Session title in the same write, shows the conversation again among the
// archived sessions and frees the title for the bot's next Bot Session (upstream set_session_read, set_session_archived,
// _retire_canonical_bot_chat_in_transaction; test_sessions_contract.py read watermark and archive retires the Bot Chat name)
func TestMarkReadsUnreadsAndRetiresTheBotSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root := madeSession(t, st)
	tip := madeSession(t, st)
	joinConversation(t, st, root, tip)
	_, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: tip, Read: true, Unread: true})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "unread" {
		t.Fatalf("a mark for read and unread gave %v, want invalid_params on unread", err)
	}
	read := func(id string) *sessionsv1.Session {
		t.Helper()
		got, err := st.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: tip, Unread: true}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{root, tip} {
		if got := read(id).GetRead(); got == nil || got.AsTime().Unix() != 0 {
			t.Errorf("after an unread mark %s reads its watermark as %v, want 0", id, got)
		}
	}
	before := time.Now().Add(-time.Second)
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: tip, Read: true}); err != nil {
		t.Fatal(err)
	}
	if got := read(root).GetRead(); got == nil || got.AsTime().Before(before) {
		t.Errorf("after a read mark the watermark is %v, want now", got)
	}
	bot, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Title: sessions.BotChat, Hidden: true})
	if err != nil {
		t.Fatal(err)
	}
	marked, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: bot.GetId(), Archived: new(true)})
	if err != nil {
		t.Fatal(err)
	}
	if !marked.GetArchived() || marked.GetAutoArchived() || marked.GetHidden() || marked.GetTitle() != "" || marked.GetTitleSource() != "" {
		t.Errorf("the archived Bot Session reads %v, want archived on purpose, shown and untitled", marked)
	}
	fresh, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Title: sessions.BotChat, Hidden: true})
	if err != nil || fresh.GetTitle() != sessions.BotChat {
		t.Errorf("a new Bot Session after the archive gave %v, %v", fresh, err)
	}
}
