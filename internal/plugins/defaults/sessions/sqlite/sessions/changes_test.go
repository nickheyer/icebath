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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// beside registers a sidecar file and directory per session under the active profile for Move/Delete tests.
type beside struct{}

func (beside) Stores() map[string]sessions.Store { return nil }

func (beside) Leaves(cfg *config.Config) []sessions.Artifacts {
	return []sessions.Artifacts{{Dir: besideIn(cfg, cfg.Profile()), Files: []sessions.Filename{{After: ".jsonl"}},
		Folders: []sessions.Filename{{}}}}
}

// besideIn returns the per-profile sidecar directory for beside.
func besideIn(cfg *config.Config, profile string) string {
	return filepath.Join(cfg.ProfileDir(profile), "beside")
}

// TestMoveCarriesSessionFiles verifies that Move migrates sidecar files and directories for every session in the moved tree
// from its previous profile to the target profile, leaving unrelated sessions untouched until Delete removes them.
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
	// seed creates the session JSONL file and tree directory under profile.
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
	// kept verifies sidecar files exist exclusively under profile (or under no profile when empty).
	kept := func(id, profile string) {
		t.Helper()
		for _, on := range []string{"default", "home", "work"} {
			for name, text := range map[string]string{id + ".jsonl": "lines for " + id, filepath.Join(id, "tree.json"): "tree for " + id} {
				data, err := os.ReadFile(filepath.Join(besideIn(st.config, on), name))
				switch {
				case on == profile && (err != nil || string(data) != text):
					t.Fatalf("%s on %s = %q (%v), want %q", name, on, data, err, text)
				case on != profile && !os.IsNotExist(err):
					t.Fatalf("%s remains on %s: %v", name, on, err)
				}
			}
		}
	}
	parent := create("default", "")
	child := create("default", parent)
	// Subagent created under a different profile must still migrate from that profile.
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
			t.Fatalf("moved session %s profile = %q (%v)", id, session.GetProfile(), err)
		}
		kept(id, "work")
	}
	kept(other, "default")
	// Moving to the same profile is a no-op for sidecar files.
	if err := st.Move(ctx, parent, "work"); err != nil {
		t.Fatal(err)
	}
	kept(parent, "work")
	removed, err := st.Delete(ctx, parent)
	if err != nil || len(removed) != 3 {
		t.Fatalf("Delete removed %v: %v", removed, err)
	}
	for _, id := range []string{parent, child, stray} {
		kept(id, "")
	}
	kept(other, "default")
}

// TestMoveCarriesChatKeysAndRoutes verifies that Move rehomes chat keys, origins, scoped routes, hygiene streaks,
// declared conversation keys, and API/local receipts into the target profile while resolving conflicts and severing
// cross-profile parent links (defect 7.9).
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
			t.Fatalf("%s = %s after move, want %s", id, got, want)
		}
	}
	if origin := storedObject(t, st, `SELECT origin_json FROM sessions WHERE id = 's-main'`); origin["profile"] != "work" || origin["chat_id"] != "7" {
		t.Fatalf("moved origin = %v", origin)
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
		t.Fatalf("routes after move = %v, want %v", routes, want)
	}
	moved := storedObject(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = 'agent:work:telegram:dm:7'`)
	if moved["profile"] != "work" || moved["session_key"] != "agent:work:telegram:dm:7" || moved["sent"] != 12.0 {
		t.Fatalf("moved route = %v", moved)
	}
	streaks := map[string]string{}
	for _, k := range []string{key, "agent:work:telegram:dm:7", "agent:home:telegram:dm:9", "agent:work:telegram:dm:9", "agent:main:telegram:dm:8"} {
		streaks[k] = fencedText(t, st, `SELECT COALESCE((SELECT failure_streak FROM gateway_hygiene_state WHERE session_key = ?), 0)`, k)
	}
	if want := map[string]string{key: "0", "agent:work:telegram:dm:7": "2", "agent:home:telegram:dm:9": "0", "agent:work:telegram:dm:9": "4",
		"agent:main:telegram:dm:8": "3"}; !maps.Equal(streaks, want) {
		t.Fatalf("hygiene streaks after move = %v, want %v", streaks, want)
	}
	declared := fencedText(t, st, `SELECT group_concat(declared_key || '=' || session_id, ' ') FROM (SELECT * FROM api_conversations
		ORDER BY declared_key)`)
	if declared != "agent:work:api:conversation:abc=s-main agent:work:api:conversation:def=w-chat" {
		t.Fatalf("declared keys after move = %s", declared)
	}
	receipt := storedObject(t, st, `SELECT receipt_json FROM api_bindings WHERE session_id = 's-main'`)
	entry, _ := receipt["entry"].(map[string]any)
	origin, _ := entry["origin"].(map[string]any)
	if receipt["profile_id"] != "work" || receipt["route"] != "agent:work:api:dm:s-main" || receipt["declared_key"] != "agent:work:api:conversation:abc" ||
		entry["session_key"] != "agent:work:api:dm:s-main" || origin["profile"] != "work" {
		t.Fatalf("API receipt after move = %v", receipt)
	}
	if got := fencedText(t, st, `SELECT profile || '|' || route FROM session_receipts WHERE session_id = 's-main'`); got != "default|agent:work:local:dm:s-main" {
		t.Fatalf("local receipt after move = %s, want default|agent:work:local:dm:s-main", got)
	}
	local := storedObject(t, st, `SELECT entry_json FROM session_receipts WHERE session_id = 's-main'`)
	if localOrigin, _ := local["origin"].(map[string]any); local["session_key"] != "agent:work:local:dm:s-main" || localOrigin["profile"] != "work" {
		t.Fatalf("local receipt entry after move = %v", local)
	}
	if topics := fencedText(t, st, `SELECT group_concat(session_id) FROM telegram_topic_bindings`); topics != "r-other" {
		t.Fatalf("remaining topic bindings = %s, want r-other", topics)
	}
	crossed, err := admin{st}.Crossed(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if all := slices.Concat(crossed.Parents, crossed.Routed, crossed.Mislabelled); len(all) != 0 {
		t.Fatalf("move left crossed records: %+v", all)
	}
}

// TestMoveToItsOwnProfileBringsTheKeyHome verifies that Move to a session's current profile still rehomes mismatched
// namespace keys, routes, and hygiene streaks into its own profile namespace.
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
		t.Fatalf("Crossed before move = %+v, %v", before, err)
	}
	if err := st.Move(ctx, "g-sess", "default"); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT profile || '|' || session_key FROM sessions WHERE id = 'g-sess'`); got != "default|agent:main:telegram:dm:1" {
		t.Fatalf("session after move = %s", got)
	}
	route := storedObject(t, st, `SELECT entry_json FROM gateway_routing WHERE scope = 'telegram' AND session_key = 'agent:main:telegram:dm:1'`)
	if route["profile"] != "default" || route["session_id"] != "g-sess" {
		t.Fatalf("route after move = %v", route)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM gateway_hygiene_state WHERE session_key = 'agent:main:telegram:dm:1' AND failure_streak = 5`); n != 1 {
		t.Fatal("hygiene streak did not move to new key")
	}
	after, err := admin{st}.Crossed(ctx)
	if err != nil || len(slices.Concat(after.Parents, after.Routed, after.Mislabelled)) != 0 {
		t.Fatalf("remaining crossed records = %+v, %v", after, err)
	}
}

// routedTo returns the target session ID from a routing entry JSON string.
func routedTo(t *testing.T, entry string) string {
	t.Helper()
	var fields map[string]any
	if err := json.Unmarshal([]byte(entry), &fields); err != nil {
		t.Fatalf("invalid routing entry JSON %s: %v", entry, err)
	}
	session, _ := fields[sessions.RouteSessionField].(string)
	return session
}

// besideSession creates a session under profile (or subagent of parent) and returns its ID.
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

// seedBeside creates dummy sidecar files under profile for session id.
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

// keptBeside verifies sidecar files exist exclusively under profile across profiles (or nowhere when profile is empty).
func keptBeside(t *testing.T, st *store, id, profile string, profiles ...string) {
	t.Helper()
	for _, on := range profiles {
		for _, name := range []string{id + ".jsonl", filepath.Join(id, "tree.json")} {
			_, err := os.Stat(filepath.Join(besideIn(st.config, on), name))
			switch {
			case on == profile && err != nil:
				t.Fatalf("%s missing from %s: %v", name, on, err)
			case on != profile && !os.IsNotExist(err):
				t.Fatalf("%s still present on %s: %v", name, on, err)
			}
		}
	}
}

// joinConversation links tip as a continuation of older within the same conversation.
func joinConversation(t *testing.T, st *store, older, tip string) {
	t.Helper()
	fencedExec(t, st, `UPDATE sessions SET conversation_id = (SELECT conversation_id FROM sessions WHERE id = ?), parent_session_id = ?,
		relation = ? WHERE id = ?`, older, older, sessions.RelationContinuation, tip)
}

// TestDeleteRemovesFilesOnEachProfile verifies that Delete removes sidecar files for each deleted session from its profile.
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
		t.Fatalf("Delete removed %v: %v", removed, err)
	}
	keptBeside(t, st, root, "", "default", "work")
	keptBeside(t, st, sub, "", "default", "work")
	keptBeside(t, st, other, "work", "default", "work")
}

// TestDeleteAndPruneThatRemoveNothingKeepFiles verifies that non-matching Delete/Prune calls leave sidecar files intact.
func TestDeleteAndPruneThatRemoveNothingKeepFiles(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	st.registry.Register(beside{})
	stays := besideSession(t, st, "default", "")
	const absent = "20260102_030405_abcdef"
	seedBeside(t, st, "default", stays)
	seedBeside(t, st, "default", absent)
	if removed, err := st.Delete(t.Context(), absent); !errors.Is(err, sessions.ErrNotFound) || len(removed) != 0 {
		t.Fatalf("Delete(missing) removed %v: %v", removed, err)
	}
	out, err := st.Prune(t.Context(), &sessionsv1.PruneRequest{Filter: &sessionsv1.Filter{ActiveBefore: timestampOf(fromSeconds(now() - 3600))}})
	if err != nil {
		t.Fatal(err)
	}
	if out.GetDeleted() != 0 || len(out.GetSessions()) != 0 {
		t.Fatalf("empty Prune returned %v, deleted=%d", out.GetSessions(), out.GetDeleted())
	}
	keptBeside(t, st, stays, "default", "default")
	keptBeside(t, st, absent, "default", "default")
}

// TestPruneRemovesFilesOnEachProfile verifies that Prune deletes sidecar files across all segments and profiles of pruned chains.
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
		t.Fatalf("Prune listed %v, deleted=%d, want tip and 2 deleted", listed, out.GetDeleted())
	}
	keptBeside(t, st, older, "", "default", "work")
	keptBeside(t, st, tip, "", "default", "work")
}

// TestArchiveReadsProfilesAndKeepsProvenance verifies profile-grouped returns from archive and auto_archived flag semantics.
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
		t.Fatalf("auto-archive returned %v, want %v", hidden, want)
	}
	if got := provenance(older); got != "1/0" {
		t.Fatalf("already-archived session provenance = %s, want 1/0", got)
	}
	if got := provenance(tip); got != "1/1" {
		t.Fatalf("auto-archived session provenance = %s, want 1/1", got)
	}
	if _, err := st.archive(ctx, tip, false); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{older, tip} {
		if got := provenance(id); got != "1/0" {
			t.Fatalf("manual archive provenance for %s = %s, want 1/0", id, got)
		}
	}
	if _, err := st.archive(ctx, "20260102_030405_abcdef", false); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("archive(missing) = %v", err)
	}
}

// TestClearRemovesTheProfile verifies that Clear deletes all sessions, subagent records, delegations, sidecar files,
// and diverts for the target profile without affecting other profiles.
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
			t.Fatalf("cleared session %s returned %v", id, err)
		}
		keptBeside(t, st, id, "", "gone", "kept")
		if _, err := os.Stat(diverts[id]); !os.IsNotExist(err) {
			t.Fatalf("cleared session %s retained divert file: %v", id, err)
		}
	}
	if _, err := st.Get(ctx, stays); err != nil {
		t.Fatalf("unrelated profile session error: %v", err)
	}
	keptBeside(t, st, stays, "kept", "gone", "kept")
	if _, err := os.Stat(diverts[stays]); err != nil {
		t.Fatalf("unrelated profile divert file error: %v", err)
	}
	if kept := fencedText(t, st, `SELECT group_concat(subagent_id) FROM resumable_subagents`); kept != "kept-subagent" {
		t.Fatalf("remaining subagent records = %q, want kept-subagent", kept)
	}
	if kept := fencedText(t, st, `SELECT group_concat(delegation_id) FROM async_delegations`); kept != "kept-unit" {
		t.Fatalf("remaining delegation rows = %q, want kept-unit", kept)
	}
}

// activityOf reads activity description, provenance, and updated timestamp via Get.
func activityOf(t *testing.T, st *store, id string) (string, string, time.Time) {
	t.Helper()
	session, err := st.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return session.GetActivity(), session.GetLastActivityProvenance(), session.GetUpdated().AsTime()
}

// storedActivity reads raw activity description and provenance columns for id.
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

// changesOf returns the number of change-log entries recorded for session id.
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

// sameMoment reports whether a and b differ by less than one millisecond.
func sameMoment(a, b time.Time) bool {
	return a.Sub(b).Abs() < time.Millisecond
}

// madeSession creates a test session in the default profile and returns its ID.
func madeSession(t *testing.T, st *store) string {
	t.Helper()
	made, err := st.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: "app"})
	if err != nil {
		t.Fatal(err)
	}
	return made.GetId()
}

// TestTouchStampsForward verifies monotonic timestamp updates, bounding/normalization, no-op handling,
// and out-of-range timestamp rejection for Touch.
func TestTouchStampsForward(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := madeSession(t, st)
	if description, provenance, _ := activityOf(t, st, id); description != "" || provenance != sessions.ProvenanceUnknown {
		t.Fatalf("new session activity=%q provenance=%q, want empty and unknown", description, provenance)
	}
	check := func(description, provenance string, at time.Time) {
		t.Helper()
		gotDescription, gotProvenance, gotAt := activityOf(t, st, id)
		if gotDescription != description || gotProvenance != provenance || !sameMoment(gotAt, at) {
			t.Fatalf("activity = %q from %q at %v, want %q from %q at %v", gotDescription, gotProvenance, gotAt, description, provenance, at)
		}
		stored, storedProvenance := storedActivity(t, st, id)
		if stored.String != description || storedProvenance.String != provenance {
			t.Fatalf("row activity = %q from %q, want %q from %q", stored.String, storedProvenance.String, description, provenance)
		}
	}
	base := time.Now().Add(-time.Hour)
	if err := st.Touch(ctx, id, base, "  reading a file ", " agent.compression\n"); err != nil {
		t.Fatal(err)
	}
	check("reading a file", sessions.ProvenanceCompression, base)
	// Ignore timestamps earlier than or equal to the latest recorded activity.
	for _, at := range []time.Time{base, base.Add(-time.Minute)} {
		written := changesOf(t, st, id)
		if err := st.Touch(ctx, id, at, "older", sessions.ProvenanceCompressionTimeout); err != nil {
			t.Fatal(err)
		}
		check("reading a file", sessions.ProvenanceCompression, base)
		if changesOf(t, st, id) != written {
			t.Fatalf("non-advancing Touch at %v wrote change row", at)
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
		t.Fatalf("zero-time Touch = %q from %q at %v (after %v)", description, provenance, at, before)
	}
	for _, missing := range []string{"", "20260102_030405_abcdef"} {
		if err := st.Touch(ctx, missing, time.Time{}, "nobody", ""); err != nil {
			t.Fatalf("Touch(%q) error: %v", missing, err)
		}
	}
	for _, far := range []time.Time{time.Unix(-1, 0), time.Unix(int64(sessions.InstantCeiling)+1, 0),
		time.Date(3000, time.January, 1, 0, 0, 0, 0, time.UTC)} {
		err := st.Touch(ctx, id, far, "far", sessions.ProvenanceCompression)
		if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "at" {
			t.Fatalf("Touch(%v) = %v, want invalid_params on at", far, err)
		}
		check("now", sessions.ProvenanceCompressionCooldown, at)
	}
}

// TestClearActivityKeepsTheStamp verifies that ClearActivity clears description and resets provenance while keeping the timestamp,
// skipping already-clear rows and ignoring missing sessions.
func TestClearActivityKeepsTheStamp(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	id := madeSession(t, st)
	// clearWrites runs ClearActivity and checks whether it produced a change-log row.
	clearWrites := func(want bool) {
		t.Helper()
		written := changesOf(t, st, id)
		if err := st.ClearActivity(ctx, id); err != nil {
			t.Fatal(err)
		}
		if got := changesOf(t, st, id) - written; (got > 0) != want {
			t.Fatalf("ClearActivity wrote %d changes, want wrote=%v", got, want)
		}
	}
	// check asserts cleared description and unknown provenance at time at.
	check := func(at time.Time) {
		t.Helper()
		description, provenance, gotAt := activityOf(t, st, id)
		stored, storedProvenance := storedActivity(t, st, id)
		if description != "" || provenance != sessions.ProvenanceUnknown || !sameMoment(gotAt, at) || stored.String != "" ||
			storedProvenance.String != sessions.ProvenanceUnknown {
			t.Fatalf("cleared activity=%q provenance=%q at %v (row=%q %q), want empty unknown at %v", description,
				provenance, gotAt, stored.String, storedProvenance.String, at)
		}
	}
	// Fresh sessions have no activity to clear.
	clearWrites(false)
	base := time.Now().Add(-time.Hour)
	if err := st.Touch(ctx, id, base, "compressing", sessions.ProvenanceCompression); err != nil {
		t.Fatal(err)
	}
	clearWrites(true)
	check(base)
	clearWrites(false)
	check(base)
	// Non-unknown provenance with blank description still triggers clearing.
	later := base.Add(time.Minute)
	if err := st.Touch(ctx, id, later, " ", sessions.ProvenanceCompressionTurnhold); err != nil {
		t.Fatal(err)
	}
	if description, provenance, _ := activityOf(t, st, id); description != "" || provenance != sessions.ProvenanceCompressionTurnhold {
		t.Fatalf("blank-text Touch = %q from %q", description, provenance)
	}
	clearWrites(true)
	check(later)
	// Unstamped sessions stay untouched on internal clearActivity calls.
	other := madeSession(t, st)
	if err := st.write(ctx, func(tx *sql.Tx) error {
		for _, session := range []string{id, other} {
			if cleared, err := clearActivity(ctx, tx, session); err != nil || cleared {
				t.Errorf("clearActivity(%s) = %v, %v", session, cleared, err)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, provenance := storedActivity(t, st, other); provenance.Valid {
		t.Fatalf("unstamped clear stored provenance %q", provenance.String)
	}
	for _, missing := range []string{"", "20260102_030405_abcdef"} {
		if err := st.ClearActivity(ctx, missing); err != nil {
			t.Fatalf("ClearActivity(%q) error: %v", missing, err)
		}
	}
}

// TestUnknownStampFollowsTheRules verifies that unknown-provenance Touch overwrites previous provenance and bounds text.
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
		t.Fatalf("Touch = %q from %q at %v (after %v)", description, provenance, at, before)
	}
	if err := st.ClearActivity(ctx, id); err != nil {
		t.Fatal(err)
	}
	cleared, clearedProvenance, clearedAt := activityOf(t, st, id)
	if cleared != "" || clearedProvenance != sessions.ProvenanceUnknown || !sameMoment(clearedAt, at) {
		t.Fatalf("cleared = %q from %q at %v, want empty unknown at %v", cleared, clearedProvenance,
			clearedAt, at)
	}
}

// TestProvenanceReadsAsVocabulary verifies that Get and Sessions normalize unrecognized or empty provenance strings to unknown.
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
			t.Errorf("Get provenance for %q = %q, want %q", stored, provenance, want)
		}
		listed, err := st.Sessions(ctx, []string{id})
		if err != nil || len(listed) != 1 || listed[0].GetLastActivityProvenance() != want {
			t.Errorf("Sessions provenance for %q = %v (%v), want %q", stored, listed, err, want)
		}
	}
}

// Mark rejects conflicting read/unread flags, propagates watermarks across conversation lineage, and retires Bot Session titles
// on explicit archive (upstream set_session_read, set_session_archived, _retire_canonical_bot_chat_in_transaction).
func TestMarkReadsUnreadsAndRetiresTheBotSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	root := madeSession(t, st)
	tip := madeSession(t, st)
	joinConversation(t, st, root, tip)
	_, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: tip, Read: true, Unread: true})
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonInvalidParams || refusal.Field != "unread" {
		t.Fatalf("conflicting Mark returned %v, want invalid_params on unread", err)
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
			t.Errorf("unread watermark on %s = %v, want 0", id, got)
		}
	}
	before := time.Now().Add(-time.Second)
	if _, err := st.Mark(ctx, &sessionsv1.MarkRequest{Id: tip, Read: true}); err != nil {
		t.Fatal(err)
	}
	if got := read(root).GetRead(); got == nil || got.AsTime().Before(before) {
		t.Errorf("read watermark = %v, want >= %v", got, before)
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
		t.Errorf("archived Bot Session = %v, want manually archived, unhidden, and untitled", marked)
	}
	fresh, err := st.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "app", Title: sessions.BotChat, Hidden: true})
	if err != nil || fresh.GetTitle() != sessions.BotChat {
		t.Errorf("new Bot Session after archive = %v, %v", fresh, err)
	}
}
