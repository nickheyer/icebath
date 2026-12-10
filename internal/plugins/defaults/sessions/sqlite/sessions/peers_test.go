package sessions

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// peerRow adds a session row of the default profile, made by the chat app telegram and started at the time, with the columns given by
// name over those
func peerRow(t *testing.T, st *store, id string, started float64, columns map[string]any) {
	t.Helper()
	names := []string{"id", "profile", "source", "started_at"}
	values := []any{id, "default", "telegram", started}
	for _, name := range slices.Sorted(maps.Keys(columns)) {
		if i := slices.Index(names, name); i >= 0 {
			values[i] = columns[name]
			continue
		}
		names, values = append(names, name), append(values, columns[name])
	}
	fencedExec(t, st, `INSERT INTO sessions (`+strings.Join(names, ", ")+`) VALUES (`+marks(len(names))+`)`, values...)
}

// peerMessage stores a message of the session
func peerMessage(t *testing.T, st *store, session string) {
	t.Helper()
	fencedExec(t, st, `INSERT INTO messages (session_id, role, content, timestamp, message_uid) VALUES (?, 'user', 'hi', 100,
		lower(hex(randomblob(8))))`, session)
}

// peerIdentity returns the chat identity of the session row as one text: surface, source, session key, user, chat, chat kind, thread,
// display name, origin, transport profile and profile, a dash for each one stored as none
func peerIdentity(t *testing.T, st *store, id string) string {
	t.Helper()
	return fencedText(t, st, `SELECT surface || '|' || source || '|' || COALESCE(session_key, '-') || '|' || COALESCE(user_id, '-') || '|' ||
		COALESCE(chat_id, '-') || '|' || COALESCE(chat_type, '-') || '|' || COALESCE(thread_id, '-') || '|' || COALESCE(display_name, '-') ||
		'|' || COALESCE(origin_json, '-') || '|' || COALESCE(transport_profile, '-') || '|' || profile FROM sessions WHERE id = ?`, id)
}

// latestOf returns the session LatestPeer takes up for the peer of the profile on telegram and whether it holds messages, an empty id for
// none
func latestOf(t *testing.T, st *store, profile string, peer *sessionsv1.Peer) (string, bool) {
	t.Helper()
	found, err := routing{st}.LatestPeer(t.Context(), profile, "telegram", peer)
	if err != nil {
		t.Fatalf("LatestPeer(%s, %v): %v", profile, peer, err)
	}
	if found == nil {
		return "", false
	}
	return found.Session.GetId(), found.Messages
}

// An empty id or session key writes nothing. A session the store does not have is made with the stamp's identity in the stamp's profile,
// the default one for none, by the chat app it is stamped with, started now and open, also under an id a delete retired. A session the
// store has takes the surface, session key, user, chat, chat kind and thread of the stamp, an empty one as none, keeps its source and
// profile, and keeps its display name, origin and transport profile unless the stamp gives them. The chat app is stored trimmed and in
// lower case (upstream test_empty_identities_are_silent_no_ops, test_record_peer_self_heals_a_missing_row,
// test_record_peer_replaces_identity_columns_and_keeps_facets_when_not_given, test_record_peer_reinserts_a_retired_id)
func TestStampPeerWritesTheChatIdentity(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	r := routing{st}
	for _, empty := range []struct {
		id  string
		key string
	}{{"", "k"}, {"o", ""}} {
		if err := r.StampPeer(ctx, empty.id, "telegram", &sessionsv1.Peer{SessionKey: empty.key}, sessions.PeerStamp{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.StampPeer(ctx, "o", "telegram", nil, sessions.PeerStamp{}); err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("an empty id or key wrote %d sessions", n)
	}

	healed := &sessionsv1.Peer{SessionKey: "telegram:7", UserId: "u7", ChatId: "7", ChatType: "dm", DisplayName: "Seven",
		Origin: `{"scope_id":"T7"}`}
	if err := r.StampPeer(ctx, "heal", " Telegram ", healed, sessions.PeerStamp{Profile: "work", TransportProfile: "bot"}); err != nil {
		t.Fatal(err)
	}
	if got, want := peerIdentity(t, st, "heal"), `telegram|telegram|telegram:7|u7|7|dm|-|Seven|{"scope_id":"T7"}|bot|work`; got != want {
		t.Fatalf("the healed session reads %q, want %q", got, want)
	}
	if got := fencedText(t, st, `SELECT created_by || '|' || conversation_id || '|' || COALESCE(ended_at, 'open') FROM sessions
		WHERE id = 'heal'`); got != st.self()+"|heal|open" {
		t.Fatalf("the healed session was made as %q", got)
	}
	if id, _ := latestOf(t, st, "work", &sessionsv1.Peer{SessionKey: "telegram:7"}); id != "heal" {
		t.Fatalf("the healed session is not taken up by its key: %q", id)
	}
	retiredMarker(t, st, "gone", now(), false)
	if err := r.StampPeer(ctx, "gone", "telegram", &sessionsv1.Peer{SessionKey: "telegram:ret"}, sessions.PeerStamp{}); err != nil {
		t.Fatal(err)
	}
	if got := peerIdentity(t, st, "gone"); got != "telegram|telegram|telegram:ret|-|-|-|-|-|-|-|default" {
		t.Fatalf("the retired id came back as %q", got)
	}

	peerRow(t, st, "rep", 100, map[string]any{"source": "cli", "user_id": "old", "chat_id": "old", "thread_id": "t-old"})
	stamp := func(peer *sessionsv1.Peer, transport string) string {
		t.Helper()
		if err := r.StampPeer(ctx, "rep", "telegram", peer, sessions.PeerStamp{Profile: "work", TransportProfile: transport}); err != nil {
			t.Fatal(err)
		}
		return peerIdentity(t, st, "rep")
	}
	if got := stamp(&sessionsv1.Peer{SessionKey: "telegram:8", UserId: "u8", ChatId: "8", ChatType: "dm", DisplayName: "Eight",
		Origin: `{"a":1}`}, "bot"); got != `telegram|cli|telegram:8|u8|8|dm|-|Eight|{"a":1}|bot|default` {
		t.Fatalf("the stamped session reads %q", got)
	}
	if got := stamp(&sessionsv1.Peer{SessionKey: "telegram:8", UserId: "u8", ChatId: "8", ChatType: "dm"}, ""); got !=
		`telegram|cli|telegram:8|u8|8|dm|-|Eight|{"a":1}|bot|default` {
		t.Fatalf("a stamp without the display name, origin and transport profile left %q", got)
	}
	if got := stamp(&sessionsv1.Peer{SessionKey: "telegram:9", DisplayName: "Otto"}, ""); got !=
		`telegram|cli|telegram:9|-|-|-|-|Otto|{"a":1}|bot|default` {
		t.Fatalf("a stamp without a user, chat and chat kind left %q", got)
	}
}

// With the ancestors the stamp lands on the session and on every session a summary ended above it, never on a branch of the chain or a
// session below it, and a branch stops the climb. It makes no session the store does not have. Without the chat app's hand-off a local
// conversation whose current session the stamp reached keeps its receipt, and with it the conversation goes to the chat app in the same
// write: its first segment takes the chat's identity, its title moves to the session the chat continues, and its receipt is released
// (upstream test_record_peer_with_ancestors_stamps_the_compression_chain_only,
// test_record_peer_with_ancestors_hands_a_moved_conversation_to_a_messaging_lane)
func TestStampPeerReachesTheCompressionChain(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	r := routing{st}
	peerRow(t, st, "a0", 100, map[string]any{"ended_at": 110.0, "end_reason": sessions.EndCompression})
	peerRow(t, st, "a1", 110, map[string]any{"parent_session_id": "a0", "relation": sessions.RelationContinuation, "ended_at": 120.0,
		"end_reason": sessions.EndCompression})
	peerRow(t, st, "a2", 120, map[string]any{"parent_session_id": "a1", "relation": sessions.RelationContinuation})
	peerRow(t, st, "fork", 130, map[string]any{"parent_session_id": "a1", "relation": sessions.RelationBranch})
	peerRow(t, st, "below", 140, map[string]any{"parent_session_id": "a2", "relation": sessions.RelationFork})
	chain := sessions.PeerStamp{Ancestors: true}
	if err := r.StampPeer(ctx, "a2", "telegram", &sessionsv1.Peer{SessionKey: "telegram:anc", ChatId: "9"}, chain); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]string{"a0": "telegram:anc|9", "a1": "telegram:anc|9", "a2": "telegram:anc|9", "fork": "-|-", "below": "-|-"} {
		if got := fencedText(t, st, `SELECT COALESCE(session_key, '-') || '|' || COALESCE(chat_id, '-') FROM sessions WHERE id = ?`, id); got != want {
			t.Fatalf("%s carries %q, want %q", id, got, want)
		}
	}
	if err := r.StampPeer(ctx, "fork", "telegram", &sessionsv1.Peer{SessionKey: "telegram:forked"}, chain); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT session_key FROM sessions WHERE id = 'a1'`); got != "telegram:anc" {
		t.Fatalf("a stamp of the branch climbed to its parent: %q", got)
	}
	if err := r.StampPeer(ctx, "absent", "telegram", &sessionsv1.Peer{SessionKey: "telegram:anc"}, chain); err != nil {
		t.Fatal(err)
	}
	if n := readCount(t, st, `SELECT COUNT(*) FROM sessions WHERE id = 'absent'`); n != 0 {
		t.Fatal("a stamp of the ancestors made a session")
	}

	epoch := begunEpoch(t, st, "local")
	facet := bindings{st}
	binding := localBinding("req-peer")
	reservedLocal(t, st, epoch, binding)
	owner, child := binding.Session, "local-peer-child"
	fencedExec(t, st, `UPDATE sessions SET title = 'Named chat', title_source = ? WHERE id = ?`, sessions.TitleUser, owner)
	if err := facet.ResetTarget(ctx, epoch, owner, bindingEntry(child)); err != nil {
		t.Fatal(err)
	}
	lane := &sessionsv1.Peer{SessionKey: "agent:main:telegram:dm:1", ChatId: "1"}
	if err := r.StampPeer(ctx, child, "telegram", lane, chain); err != nil {
		t.Fatal(err)
	}
	if receipt, err := facet.Receipt(ctx, owner); err != nil || receipt.Target() != child {
		t.Fatalf("a stamp without the hand-off released the receipt: %+v, %v", receipt, err)
	}
	if got := fencedText(t, st, `SELECT session_key FROM sessions WHERE id = ?`, owner); got != binding.Route {
		t.Fatalf("a stamp without the hand-off moved the first segment to %q", got)
	}
	if err := r.StampPeer(ctx, child, "telegram", lane, sessions.PeerStamp{Ancestors: true, Messaging: true}); err != nil {
		t.Fatal(err)
	}
	_, err := facet.Receipt(ctx, owner)
	refusedWith(t, err, fault.ReasonStorageUnavailable, "the receipt of a conversation handed to the chat app")
	if got := fencedText(t, st, `SELECT session_key || '|' || surface || '|' || chat_id FROM sessions WHERE id = ?`, owner); got !=
		"agent:main:telegram:dm:1|telegram|1" {
		t.Fatalf("the first segment carries %q, want the chat's identity", got)
	}
	if got := fencedText(t, st, `SELECT title FROM sessions WHERE id = ?`, child); got != "Named chat" {
		t.Fatalf("the session the chat continues is titled %q", got)
	}
}

// The session key takes up the latest open session of the profile, one with messages before one without and then the most recent
// activity, matched by the chat app as every writer stores it. A session a completed handoff moved here stays a candidate whatever end
// it carries, and one that a summary ended does not. The session comes with its helper usage and its live owner. An empty session key
// and an unknown peer find nothing, and the key never reaches another profile (upstream test_latest_for_peer_reads_none_for_an_unknown_peer,
// test_latest_for_peer_prefers_messages_then_recency, test_latest_for_peer_admits_open_recoverable_and_handed_off_rows,
// test_latest_for_peer_still_finds_hidden_and_archived_rows, test_gateway_session_peer_round_trip_and_recovery)
func TestLatestPeerTakesUpTheChatSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	key := &sessionsv1.Peer{SessionKey: "telegram:p"}
	if id, _ := latestOf(t, st, "default", &sessionsv1.Peer{ChatId: "c", ChatType: "dm"}); id != "" {
		t.Fatalf("a peer without a session key took up %q", id)
	}
	if id, _ := latestOf(t, st, "default", key); id != "" {
		t.Fatalf("an unknown peer took up %q", id)
	}
	peerRow(t, st, "p-old", 100, map[string]any{"session_key": "telegram:p"})
	peerRow(t, st, "p-mid", 200, map[string]any{"session_key": "telegram:p"})
	peerRow(t, st, "p-new", 300, map[string]any{"session_key": "telegram:p", "hidden": 1, "archived": 1})
	if id, messages := latestOf(t, st, "default", key); id != "p-new" || messages {
		t.Fatalf("without messages the key took up %q, %v, want the newest hidden and archived session", id, messages)
	}
	peerMessage(t, st, "p-old")
	if id, messages := latestOf(t, st, "default", key); id != "p-old" || !messages {
		t.Fatalf("the key took up %q, %v, want the session with messages", id, messages)
	}
	peerMessage(t, st, "p-mid")
	fencedExec(t, st, `UPDATE sessions SET last_activity_at = 1000, owner = ?, owner_since = 50 WHERE id = 'p-old'`, st.self())
	fencedExec(t, st, `INSERT INTO session_model_usage (session_id, model, task, api_call_count) VALUES ('p-old', 'model-a', 'title', 2)`)
	found, err := routing{st}.LatestPeer(ctx, "default", "TELEGRAM", key)
	if err != nil || found == nil || found.Session.GetId() != "p-old" || !found.Messages {
		t.Fatalf("the most recent activity did not win: %+v, %v", found, err)
	}
	if found.Session.GetPeer().GetSessionKey() != "telegram:p" || found.Session.GetHelpers()["title"].GetApiCalls() != 2 ||
		!found.Session.GetOwner().GetHere() {
		t.Fatalf("the session taken up reads key %q, helpers %v, owner %v", found.Session.GetPeer().GetSessionKey(),
			found.Session.GetHelpers(), found.Session.GetOwner())
	}
	if id, _ := latestOf(t, st, "work", key); id != "" {
		t.Fatalf("the key reached another profile's session %q", id)
	}

	closed := &sessionsv1.Peer{SessionKey: "telegram:r"}
	peerRow(t, st, "r-closed", 100, map[string]any{"session_key": "telegram:r", "ended_at": 150.0, "end_reason": sessions.EndCompression})
	if id, _ := latestOf(t, st, "default", closed); id != "" {
		t.Fatalf("a session a summary ended was taken up: %q", id)
	}
	peerRow(t, st, "r-handoff", 200, map[string]any{"session_key": "telegram:r", "handoff_state": "completed", "ended_at": 250.0,
		"end_reason": sessions.EndNewSession})
	if id, _ := latestOf(t, st, "default", closed); id != "r-handoff" {
		t.Fatalf("the session a handoff moved here was not taken up: %q", id)
	}
}

// A session of the same peer that ended at a reset after a candidate's last activity fences the candidate on both arms, and a session
// started after the reset is taken up. The chat, chat kind, user and thread arm runs only when no session has the key and the peer names
// a chat and a chat kind, takes up only a session with messages, matches each column as text, a thread of none only none, and keeps to
// the chat app and the profile, where a reset of another profile fences nothing (upstream
// test_latest_for_peer_is_fenced_by_a_later_reset_boundary, test_gateway_session_recovery_does_not_cross_newer_reset_boundary,
// test_latest_for_peer_falls_back_to_the_peer_tuple_only_with_chat_id_and_type_and_messages,
// test_latest_for_peer_tuple_arm_keeps_to_the_store_owners_rows, test_peer_fallback_never_adopts_a_sibling_profiles_row,
// test_peer_fallback_reset_boundary_is_profile_fenced)
func TestLatestPeerFallsBackToTheChat(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	key := &sessionsv1.Peer{SessionKey: "telegram:f"}
	peerRow(t, st, "f-cand", 100, map[string]any{"session_key": "telegram:f"})
	peerMessage(t, st, "f-cand")
	peerRow(t, st, "f-boundary", 200, map[string]any{"session_key": "telegram:f", "ended_at": 300.0, "end_reason": sessions.EndReset})
	if id, _ := latestOf(t, st, "default", key); id != "" {
		t.Fatalf("the key reached behind a reset to %q", id)
	}
	peerRow(t, st, "f-after", 400, map[string]any{"session_key": "telegram:f"})
	if id, _ := latestOf(t, st, "default", key); id != "f-after" {
		t.Fatalf("the session after the reset was not taken up: %q", id)
	}

	chat := func(user, thread string) *sessionsv1.Peer {
		return &sessionsv1.Peer{SessionKey: "telegram:t-new", UserId: user, ChatId: "42", ChatType: "dm", ThreadId: thread}
	}
	peerRow(t, st, "t-1", 100, map[string]any{"session_key": "telegram:t-old", "user_id": "u", "chat_id": "42", "chat_type": "dm"})
	if id, _ := latestOf(t, st, "default", &sessionsv1.Peer{SessionKey: "telegram:t-new", UserId: "u", ChatId: "42"}); id != "" {
		t.Fatalf("a peer without a chat kind took up %q", id)
	}
	if id, _ := latestOf(t, st, "default", chat("u", "")); id != "" {
		t.Fatalf("a session without messages was taken up by the chat: %q", id)
	}
	peerMessage(t, st, "t-1")
	if id, messages := latestOf(t, st, "default", chat("u", "")); id != "t-1" || !messages {
		t.Fatalf("the chat took up %q, %v, want t-1 with messages", id, messages)
	}
	if id, _ := latestOf(t, st, "default", chat("u", "9")); id != "" {
		t.Fatalf("another thread took up %q", id)
	}
	if found, err := (routing{st}).LatestPeer(t.Context(), "default", "discord", chat("u", "")); err != nil || found != nil {
		t.Fatalf("another chat app took up %v, %v", found, err)
	}

	sibling := &sessionsv1.Peer{SessionKey: "agent:main:telegram:dm:77", UserId: "77", ChatId: "77", ChatType: "dm"}
	peerRow(t, st, "sibling", 500, map[string]any{"profile": "bot2", "session_key": "agent:bot2:telegram:dm:77", "user_id": "77",
		"chat_id": "77", "chat_type": "dm"})
	peerMessage(t, st, "sibling")
	if id, _ := latestOf(t, st, "default", sibling); id != "" {
		t.Fatalf("the chat took up another profile's session %q", id)
	}
	peerRow(t, st, "own", 100, map[string]any{"session_key": "agent:main:telegram:dm:77:old", "user_id": "77", "chat_id": "77",
		"chat_type": "dm", "last_activity_at": 1.0})
	peerMessage(t, st, "own")
	if id, _ := latestOf(t, st, "default", sibling); id != "own" {
		t.Fatalf("the chat took up %q, want the profile's own older session", id)
	}
	peerRow(t, st, "sibling-reset", 600, map[string]any{"profile": "bot2", "session_key": "agent:bot2:telegram:dm:77:r", "user_id": "77",
		"chat_id": "77", "chat_type": "dm", "ended_at": 700.0, "end_reason": sessions.EndReset})
	if id, _ := latestOf(t, st, "default", sibling); id != "own" {
		t.Fatalf("another profile's reset fenced the chat: %q", id)
	}
	peerRow(t, st, "own-reset", 600, map[string]any{"session_key": "agent:main:telegram:dm:77:r2", "user_id": "77", "chat_id": "77",
		"chat_type": "dm", "ended_at": 700.0, "end_reason": sessions.EndReset})
	if id, _ := latestOf(t, st, "default", sibling); id != "" {
		t.Fatalf("the profile's own reset left %q to take up", id)
	}
}

// A session an agent started for a task never takes a chat's route from its parent, on either arm, also when a stamp moved it onto the
// chat app, unless a person moved the chat onto it, a reset continued the chat in it, or it is a branch a person made (upstream
// test_delegate_child_route_guard: TestPeerRecoveryExcludesDelegateChildren)
func TestLatestPeerLeavesOutTaskSessions(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	route := map[string]any{"session_key": "agent:main:telegram:dm:42", "user_id": "u1", "chat_id": "42", "chat_type": "dm", "thread_id": "54287"}
	peer := &sessionsv1.Peer{SessionKey: "agent:main:telegram:dm:42", UserId: "u1", ChatId: "42", ChatType: "dm", ThreadId: "54287"}
	child := func(id, parent string, started float64, columns map[string]any) {
		t.Helper()
		all := maps.Clone(route)
		maps.Copy(all, columns)
		all["parent_session_id"] = parent
		peerRow(t, st, id, started, all)
		peerMessage(t, st, id)
	}
	peerRow(t, st, "parent", 100, route)
	peerMessage(t, st, "parent")
	child("worker", "parent", 200, map[string]any{"relation": sessions.RelationSubagent})
	if id, _ := latestOf(t, st, "default", peer); id != "parent" {
		t.Fatalf("the chat took up %q, want the parent over its task session", id)
	}
	other := &sessionsv1.Peer{SessionKey: "agent:main:telegram:dm:other", UserId: "u1", ChatId: "42", ChatType: "dm", ThreadId: "54287"}
	if id, _ := latestOf(t, st, "default", other); id != "parent" {
		t.Fatalf("the chat arm took up %q, want the parent", id)
	}

	// A subagent session that a stamp moved onto the chat app keeps its source, and stays left out until the chat is moved onto it. Once
	// it ends, the chat goes back to the parent
	peerRow(t, st, "relabelled", 300, map[string]any{"source": sessions.SourceSubagent, "parent_session_id": "parent"})
	peerMessage(t, st, "relabelled")
	if err := (routing{st}).StampPeer(t.Context(), "relabelled", "telegram", peer, sessions.PeerStamp{}); err != nil {
		t.Fatal(err)
	}
	if got := fencedText(t, st, `SELECT surface || '|' || source FROM sessions WHERE id = 'relabelled'`); got != "telegram|subagent" {
		t.Fatalf("the stamped task session reads %q", got)
	}
	if id, _ := latestOf(t, st, "default", peer); id != "parent" {
		t.Fatalf("the chat took up %q, want the parent over the stamped task session", id)
	}
	fencedExec(t, st, `UPDATE sessions SET model_config = ? WHERE id = 'relabelled'`, `{"`+sessions.ChatAdoptedKey+`":true}`)
	if id, _ := latestOf(t, st, "default", peer); id != "relabelled" {
		t.Fatalf("the task session the chat was moved onto was not taken up: %q", id)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 350, end_reason = ? WHERE id = 'relabelled'`, sessions.EndNewSession)
	if id, _ := latestOf(t, st, "default", peer); id != "parent" {
		t.Fatalf("with the task session ended the chat took up %q", id)
	}
	// A switch away from the parent never hands the chat to the task session still running
	fencedExec(t, st, `UPDATE sessions SET ended_at = 400, end_reason = ? WHERE id = 'parent'`, sessions.EndSwitch)
	if id, _ := latestOf(t, st, "default", peer); id != "" {
		t.Fatalf("a switch away from the parent handed the chat to %q", id)
	}

	child("branch", "parent", 700, map[string]any{"relation": sessions.RelationBranch})
	if id, _ := latestOf(t, st, "default", peer); id != "branch" {
		t.Fatalf("the branch a person made did not keep its route: %q", id)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 800, end_reason = ? WHERE id = 'branch'`, sessions.EndReset)
	child("continued", "branch", 900, map[string]any{"source": sessions.SourceSubagent, "surface": "telegram",
		"model_config": `{"` + resetMarker + `":"branch"}`})
	if id, _ := latestOf(t, st, "default", peer); id != "continued" {
		t.Fatalf("the session a reset continued the chat in was left out: %q", id)
	}
}

// The origin of a delivery finds the newest open keyed session of the profile in the chat, the chat app compared with ASCII letters
// folded only, and in the thread when one is given, an empty thread matching none. With a user, that user's newest session wins and
// several sessions of none of them read none; without one, sessions of more than one user read none, each user read without surrounding
// space. An empty chat app or chat reads none (upstream test_session_for_origin_*, test_find_session_by_origin_matching_rules)
func TestSessionForOriginPicksTheChatSession(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	ctx := t.Context()
	text := func(value string) *string { return &value }
	origin := func(platform, chat string, thread, user *string) string {
		t.Helper()
		id, err := routing{st}.SessionForOrigin(ctx, "default", platform, chat, thread, user)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	peerRow(t, st, "o-1", 100, map[string]any{"session_key": "telegram:o", "chat_id": "100", "user_id": "alice"})
	peerRow(t, st, "o-unkeyed", 200, map[string]any{"chat_id": "100"})
	peerRow(t, st, "o-blank", 300, map[string]any{"session_key": "", "chat_id": "100"})
	for _, empty := range [][2]string{{"", "100"}, {"telegram", ""}} {
		if id := origin(empty[0], empty[1], nil, nil); id != "" {
			t.Fatalf("an empty chat app or chat found %q", id)
		}
	}
	if id := origin("Telegram", "100", nil, nil); id != "o-1" {
		t.Fatalf("the chat found %q, want o-1", id)
	}
	if id := origin("telegram", "101", nil, nil); id != "" {
		t.Fatalf("another chat found %q", id)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 150, end_reason = ? WHERE id = 'o-1'`, sessions.EndIdle)
	if id := origin("telegram", "100", nil, nil); id != "" {
		t.Fatalf("an ended session or an unkeyed one was found: %q", id)
	}

	peerRow(t, st, "o-t1", 100, map[string]any{"session_key": "telegram:o1", "chat_id": "200", "thread_id": "t1"})
	peerRow(t, st, "o-t2", 200, map[string]any{"session_key": "telegram:o2", "chat_id": "200", "thread_id": "t2"})
	peerRow(t, st, "o-none", 300, map[string]any{"session_key": "telegram:o3", "chat_id": "201"})
	for _, step := range []struct {
		chat   string
		thread *string
		want   string
	}{{"200", text("t1"), "o-t1"}, {"200", text("t3"), ""}, {"201", text(""), "o-none"}, {"200", nil, "o-t2"}} {
		if id := origin("telegram", step.chat, step.thread, nil); id != step.want {
			t.Fatalf("chat %s in thread %v found %q, want %q", step.chat, step.thread, id, step.want)
		}
	}

	peerRow(t, st, "o-a", 100, map[string]any{"session_key": "telegram:oa", "chat_id": "300", "user_id": "alice"})
	peerRow(t, st, "o-b", 200, map[string]any{"session_key": "telegram:ob", "chat_id": "300", "user_id": "bob"})
	for user, want := range map[string]string{"": "", "alice": "o-a", "bob": "o-b", "carol": ""} {
		if id := origin("telegram", "300", nil, text(user)); id != want {
			t.Fatalf("user %q found %q, want %q", user, id, want)
		}
	}
	if id := origin("telegram", "300", nil, nil); id != "" {
		t.Fatalf("two users without a user named found %q", id)
	}
	fencedExec(t, st, `UPDATE sessions SET ended_at = 250, end_reason = ? WHERE id = 'o-b'`, sessions.EndIdle)
	if id := origin("telegram", "300", nil, text("carol")); id != "o-a" {
		t.Fatalf("the one session left was not found for another user: %q", id)
	}

	peerRow(t, st, "o-umlaut", 100, map[string]any{"source": "Ärger", "session_key": "telegram:um", "chat_id": "500"})
	if id := origin("äRGER", "500", nil, nil); id != "" {
		t.Fatalf("a letter outside ASCII was folded: %q", id)
	}
	if id := origin("ÄRGER", "500", nil, nil); id != "o-umlaut" {
		t.Fatalf("the ASCII letters were not folded: %q", id)
	}
	peerRow(t, st, "o-ws1", 100, map[string]any{"session_key": "telegram:ws1", "chat_id": "600", "user_id": "alice"})
	peerRow(t, st, "o-ws2", 200, map[string]any{"session_key": "telegram:ws2", "chat_id": "600", "user_id": " alice "})
	if id := origin("telegram", "600", nil, nil); id != "o-ws2" {
		t.Fatalf("one user written with spaces read as two: %q", id)
	}
	peerRow(t, st, "o-work", 100, map[string]any{"profile": "work", "session_key": "telegram:w", "chat_id": "400"})
	if id := origin("telegram", "400", nil, nil); id != "" {
		t.Fatalf("another profile's session was found: %q", id)
	}
}
