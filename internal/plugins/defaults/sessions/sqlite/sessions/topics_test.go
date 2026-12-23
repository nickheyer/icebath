package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// topicStore opens a store with pre-created telegram sessions and returns its telegram TopicStore.
func topicStore(t *testing.T, ids ...string) (*store, sessions.TopicStore) {
	t.Helper()
	st, _ := openTestStore(t, t.TempDir())
	for _, id := range ids {
		if _, err := st.Create(t.Context(), &sessionsv1.Session{Id: id, Profile: "default", Source: "telegram"}); err != nil {
			t.Fatal(err)
		}
	}
	topics, ok := st.Routing().Topics("telegram")
	if !ok {
		t.Fatal("missing topic store for telegram")
	}
	return st, topics
}

// topicHeld returns the session id bound to thread, or "" if unbound.
func topicHeld(t *testing.T, topics sessions.TopicStore, profile, chat, thread string) string {
	t.Helper()
	binding, err := topics.Topic(t.Context(), profile, chat, thread)
	if err != nil {
		t.Fatal(err)
	}
	if binding == nil {
		return ""
	}
	return binding.Session
}

// Topics returns a store only for platforms declaring both mode and binding tables in the schema.
func TestTopicTablesFollowTheSchema(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, platform := range []string{"telegram", "Telegram"} {
		if _, ok := st.Routing().Topics(platform); !ok {
			t.Fatalf("%s missing topic tables", platform)
		}
	}
	for _, platform := range []string{"", "discord", "gateway", "telegram_topic", "telegram; DROP TABLE sessions"} {
		if _, ok := st.Routing().Topics(platform); ok {
			t.Fatalf("%q unexpectedly returned topic tables", platform)
		}
	}
}

// Topic modes are keyed to the enabling user and profile, preserving activated_at across disable/re-enable cycles.
func TestTopicModesAreKeyedToTheEnablingUser(t *testing.T) {
	t.Parallel()
	st, topics := topicStore(t)
	ctx := t.Context()
	yes, no := true, false
	if err := topics.EnableTopics(ctx, "", "c", "u1", &yes, &no); err != nil {
		t.Fatal(err)
	}
	var activated float64
	var flags, users, checked any
	if err := readDB(t, st).QueryRowContext(ctx, `SELECT activated_at, topics_enabled, users_create_topics, checked_at FROM telegram_topic_modes
		WHERE profile = 'default' AND chat_id = 'c'`).Scan(&activated, &flags, &users, &checked); err != nil {
		t.Fatal(err)
	}
	if flags != int64(1) || users != int64(0) || checked == nil {
		t.Fatalf("flags = %v, %v, checked=%v", flags, users, checked)
	}
	for user, want := range map[string]bool{"u1": true, "u2": false} {
		if on, err := topics.TopicsOn(ctx, " default ", "c", user); err != nil || on != want {
			t.Fatalf("TopicsOn(%s) = %v, %v", user, on, err)
		}
	}
	if err := topics.DisableTopics(ctx, "default", "c", true); err != nil {
		t.Fatal(err)
	}
	if on, _ := topics.TopicsOn(ctx, "default", "c", "u1"); on {
		t.Fatal("TopicsOn remained true after DisableTopics")
	}
	if err := topics.EnableTopics(ctx, "default", "c", "u2", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Every EnableTopics call refreshes checked_at even when capability flags are nil.
	var again, stamped float64
	if err := readDB(t, st).QueryRowContext(ctx, `SELECT activated_at, topics_enabled, checked_at, updated_at FROM telegram_topic_modes
		WHERE chat_id = 'c'`).Scan(&again, &flags, &checked, &stamped); err != nil {
		t.Fatal(err)
	}
	if again != activated || flags != nil || checked != stamped {
		t.Fatalf("re-enabled mode: activated_at=%v (want %v), flags=%v, checked_at=%v (want %v)", again, activated, flags, checked, stamped)
	}
	if on, _ := topics.TopicsOn(ctx, "default", "c", "u1"); on {
		t.Fatal("TopicsOn stayed true for previous user after re-enable")
	}
	if on, _ := topics.TopicsOn(ctx, "work", "c", "u2"); on {
		t.Fatal("TopicsOn leaked across profiles")
	}
}

// BindTopic preserves linked_at on rebind, blocks duplicate session bindings unless moving within a profile, and enforces Expected CAS.
func TestTopicBindings(t *testing.T) {
	t.Parallel()
	_, topics := topicStore(t, "s1", "s2", "s3", "s-old", "s-new")
	ctx := t.Context()
	bind := func(profile, chat, thread, session string) sessions.TopicBind {
		return sessions.TopicBind{Profile: profile, Chat: chat, Thread: thread, User: "u", Key: "k", Session: session}
	}
	before := time.Now().Add(-time.Second)
	if ok, err := topics.BindTopic(ctx, bind("", "c", "t1", "s1")); !ok || err != nil {
		t.Fatalf("bound %v, %v", ok, err)
	}
	first, err := topics.Topic(ctx, "default", "c", "t1")
	if err != nil || first == nil || first.Profile != "default" || first.Mode != sessions.TopicAuto || first.Linked.Before(before) ||
		!first.Linked.Equal(first.Updated) {
		t.Fatalf("binding = %+v, %v", first, err)
	}
	if found, err := topics.SessionTopic(ctx, "s1"); err != nil || found == nil || *found != *first {
		t.Fatalf("SessionTopic = %+v, %v", found, err)
	}
	again := bind("", "c", "t1", "s1")
	again.User, again.Key, again.Mode = "u2", "k2", sessions.TopicRestored
	if ok, err := topics.BindTopic(ctx, again); !ok || err != nil {
		t.Fatal(err)
	}
	refreshed, _ := topics.Topic(ctx, "", "c", "t1")
	if !refreshed.Linked.Equal(first.Linked) || refreshed.User != "u2" || refreshed.Key != "k2" || refreshed.Mode != sessions.TopicRestored {
		t.Fatalf("rebind = %+v", refreshed)
	}
	for _, elsewhere := range []sessions.TopicBind{bind("", "c", "t2", "s1"), bind("", "c2", "t1", "s1"), bind("work", "c", "t1", "s1")} {
		_, err := topics.BindTopic(ctx, elsewhere)
		if linked, ok := errors.AsType[*sessions.TopicLinked](err); !ok || linked.Session != "s1" || !errors.Is(err, fault.ErrConflict) {
			t.Fatalf("binding linked session elsewhere returned %v", err)
		}
	}
	if topicHeld(t, topics, "", "c", "t2") != "" || topicHeld(t, topics, "work", "c", "t1") != "" {
		t.Fatal("refused bind modified bindings")
	}
	// Moving a session within the same profile clears its old binding in the same write; cross-profile moves fail.
	moved := bind("", "c", "t2", "s1")
	moved.Move = true
	if ok, err := topics.BindTopic(ctx, moved); !ok || err != nil || topicHeld(t, topics, "", "c", "t1") != "" || topicHeld(t, topics, "", "c", "t2") != "s1" {
		t.Fatalf("moved = %v, %v", ok, err)
	}
	moved.Profile = "work"
	if _, err := topics.BindTopic(ctx, moved); !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("cross-profile move returned %v", err)
	}
	// Rebinding a topic to a new session frees the previous session for other topics.
	if ok, err := topics.BindTopic(ctx, bind("", "c", "t", "s-old")); !ok || err != nil {
		t.Fatal(err)
	}
	if ok, err := topics.BindTopic(ctx, bind("", "c", "t", "s2")); !ok || err != nil || topicHeld(t, topics, "", "c", "t") != "s2" {
		t.Fatalf("rebound = %v, %v", ok, err)
	}
	if found, _ := topics.SessionTopic(ctx, "s-old"); found != nil {
		t.Fatalf("previous session remained bound: %+v", found)
	}
	// Expected enforces compare-and-swap against the current binding.
	swap := bind("", "c", "t", "s-new")
	swap.Expected = "s-old"
	if ok, err := topics.BindTopic(ctx, swap); ok || err != nil || topicHeld(t, topics, "", "c", "t") != "s2" {
		t.Fatalf("stale swap = %v, %v", ok, err)
	}
	swap.Expected = "s2"
	if ok, err := topics.BindTopic(ctx, swap); !ok || err != nil || topicHeld(t, topics, "", "c", "t") != "s-new" {
		t.Fatalf("valid swap = %v, %v", ok, err)
	}
	cleared := bind("", "c", "t9", "s3")
	cleared.Expected = "s0"
	if ok, err := topics.BindTopic(ctx, cleared); ok || err != nil || topicHeld(t, topics, "", "c", "t9") != "" {
		t.Fatalf("swap on unbound topic = %v, %v", ok, err)
	}
	// Missing sessions fail with ErrNotFound without writing a binding.
	if _, err := topics.BindTopic(ctx, bind("", "c", "t8", "ghost")); !errors.Is(err, sessions.ErrNotFound) || topicHeld(t, topics, "", "c", "t8") != "" {
		t.Fatalf("bind of missing session returned %v", err)
	}
}

// ChatTopics orders bindings by recency within profile and chat, and deleting a session cascades to its binding.
func TestTopicBindingsListAndCascade(t *testing.T) {
	t.Parallel()
	st, topics := topicStore(t, "s1", "s2", "s3")
	ctx := t.Context()
	for _, each := range [][3]string{{"c", "t1", "s1"}, {"other", "t2", "s2"}, {"c", "t3", "s3"}} {
		if _, err := topics.BindTopic(ctx, sessions.TopicBind{Chat: each[0], Thread: each[1], User: "u", Key: "k", Session: each[2]}); err != nil {
			t.Fatal(err)
		}
	}
	// Set explicit timestamps with t3 newer so rebinding t1 verifies ordering by updated_at.
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE telegram_topic_bindings SET updated_at = CASE thread_id WHEN 't3' THEN 200 ELSE 100 END,
			linked_at = CASE thread_id WHEN 't3' THEN 200 ELSE 100 END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if listed, _ := topics.ChatTopics(ctx, "", "c"); len(listed) != 2 || listed[0].Thread != "t3" {
		t.Fatalf("ChatTopics before rebind = %+v", listed)
	}
	if _, err := topics.BindTopic(ctx, sessions.TopicBind{Chat: "c", Thread: "t1", User: "u", Key: "k", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	listed, err := topics.ChatTopics(ctx, "default", "c")
	if err != nil {
		t.Fatal(err)
	}
	var threads []string
	for _, binding := range listed {
		threads = append(threads, binding.Thread)
	}
	if !slices.Equal(threads, []string{"t1", "t3"}) {
		t.Fatalf("ChatTopics = %v, want [t1 t3]", threads)
	}
	if listed, _ := topics.ChatTopics(ctx, "work", "c"); len(listed) != 0 {
		t.Fatalf("cross-profile ChatTopics = %+v", listed)
	}
	if _, err := st.Delete(ctx, "s3"); err != nil {
		t.Fatal(err)
	}
	if topicHeld(t, topics, "", "c", "t3") != "" {
		t.Fatal("deleted session retained topic binding")
	}
	if found, _ := topics.SessionTopic(ctx, "s3"); found != nil {
		t.Fatalf("deleted session binding = %+v", found)
	}
}

// rekeyTopics updates modes, bindings, and chat-namespaced keys while rejecting conflicts; purgeTopics deletes only rows for that profile.
func TestTopicRowsFollowTheProfile(t *testing.T) {
	t.Parallel()
	st, topics := topicStore(t, "s1", "s2", "s3", "s4")
	ctx := t.Context()
	held := func(profile, chat, thread string) *sessions.TopicBinding {
		t.Helper()
		binding, err := topics.Topic(ctx, profile, chat, thread)
		if err != nil {
			t.Fatal(err)
		}
		return binding
	}
	if err := topics.EnableTopics(ctx, "old", "c", "c", nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, each := range []sessions.TopicBind{
		{Profile: "old", Chat: "c", Thread: "t1", User: "c", Key: namespace("old") + "telegram:dm:c:t1", Session: "s1"},
		{Profile: "other", Chat: "c", Thread: "t2", User: "c", Key: namespace("old") + "telegram:dm:c:t2", Session: "s2"},
		{Profile: "other", Chat: "d", Thread: "t3", User: "d", Key: namespace("other") + "telegram:dm:d:t3", Session: "s3"},
	} {
		if _, err := topics.BindTopic(ctx, each); err != nil {
			t.Fatal(err)
		}
	}
	rekey := func(old, renamed string) error {
		return st.write(ctx, func(tx *sql.Tx) error { return rekeyTopics(ctx, tx, old, renamed) })
	}
	if err := rekey("old", "new"); err != nil {
		t.Fatal(err)
	}
	if on, err := topics.TopicsOn(ctx, "new", "c", "c"); err != nil || !on {
		t.Fatalf("renamed profile TopicsOn = %v, %v", on, err)
	}
	if on, _ := topics.TopicsOn(ctx, "old", "c", "c"); on {
		t.Fatal("old profile retained TopicsOn after rename")
	}
	if moved := held("new", "c", "t1"); moved == nil || moved.Session != "s1" || moved.Key != namespace("new")+"telegram:dm:c:t1" {
		t.Fatalf("renamed binding = %+v", moved)
	}
	if kept := held("other", "c", "t2"); kept == nil || kept.Key != namespace("new")+"telegram:dm:c:t2" {
		t.Fatalf("namespaced binding = %+v", kept)
	}
	if untouched := held("other", "d", "t3"); untouched == nil || untouched.Key != namespace("other")+"telegram:dm:d:t3" {
		t.Fatalf("unrelated namespace binding = %+v", untouched)
	}
	// Conflicts in modes or bindings fail the rename atomically.
	if err := topics.EnableTopics(ctx, "old", "c", "c", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := rekey("old", "new"); err == nil || !strings.Contains(err.Error(), `chat "c"`) {
		t.Fatalf("conflicting chat rename returned %v", err)
	}
	if on, _ := topics.TopicsOn(ctx, "old", "c", "c"); !on {
		t.Fatal("refused rename modified mode")
	}
	fencedExec(t, st, `DELETE FROM telegram_topic_modes WHERE profile = 'old'`)
	if _, err := topics.BindTopic(ctx, sessions.TopicBind{Profile: "old", Chat: "c", Thread: "t1", User: "c", Key: "k", Session: "s4"}); err != nil {
		t.Fatal(err)
	}
	if err := rekey("old", "new"); err == nil || !strings.Contains(err.Error(), `topic "t1"`) {
		t.Fatalf("conflicting topic rename returned %v", err)
	}
	if left := held("old", "c", "t1"); left == nil || left.Session != "s4" {
		t.Fatalf("refused rename modified binding: %+v", left)
	}
	if err := st.write(ctx, func(tx *sql.Tx) error { return purgeTopics(ctx, tx, "new") }); err != nil {
		t.Fatal(err)
	}
	if on, _ := topics.TopicsOn(ctx, "new", "c", "c"); on {
		t.Fatal("purged profile retained TopicsOn")
	}
	if held("new", "c", "t1") != nil || held("other", "c", "t2") != nil {
		t.Fatal("purged profile or namespace retained bindings")
	}
	if held("other", "d", "t3") == nil || held("old", "c", "t1") == nil {
		t.Fatal("purge deleted bindings from unrelated profiles")
	}
}

// DeleteTopic disables topic mode when deleting the chat's last binding, and DisableTopics clears bindings only for that profile.
func TestTopicDeletesAndClears(t *testing.T) {
	t.Parallel()
	_, topics := topicStore(t, "s1", "s2", "s3")
	ctx := t.Context()
	if err := topics.EnableTopics(ctx, "", "c", "c", nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, each := range [][3]string{{"", "t1", "s1"}, {"", "t2", "s2"}, {"work", "t1", "s3"}} {
		if _, err := topics.BindTopic(ctx, sessions.TopicBind{Profile: each[0], Chat: "c", Thread: each[1], User: "c", Key: "k", Session: each[2]}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := topics.DeleteTopic(ctx, "", "c", "t9"); n != 0 || err != nil {
		t.Fatalf("deleted %d, %v", n, err)
	}
	if n, err := topics.DeleteTopic(ctx, "", "c", "t1"); n != 1 || err != nil || topicHeld(t, topics, "", "c", "t2") != "s2" {
		t.Fatalf("deleted %d, %v", n, err)
	}
	if on, _ := topics.TopicsOn(ctx, "", "c", "c"); !on {
		t.Fatal("topics disabled prematurely while bindings remained")
	}
	if n, err := topics.DeleteTopic(ctx, "", "c", "t2"); n != 1 || err != nil {
		t.Fatalf("deleted %d, %v", n, err)
	}
	if on, _ := topics.TopicsOn(ctx, "", "c", "c"); on {
		t.Fatal("topics remained enabled after deleting last binding")
	}
	if err := topics.EnableTopics(ctx, "", "c", "c", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := topics.BindTopic(ctx, sessions.TopicBind{Chat: "c", Thread: "t1", User: "c", Key: "k", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := topics.DisableTopics(ctx, "", "c", false); err != nil || topicHeld(t, topics, "", "c", "t1") != "s1" {
		t.Fatalf("DisableTopics(clear=false) dropped binding: %v", err)
	}
	if err := topics.DisableTopics(ctx, "", "c", true); err != nil || topicHeld(t, topics, "", "c", "t1") != "" || topicHeld(t, topics, "work", "c", "t1") != "s3" {
		t.Fatalf("DisableTopics(clear=true) left %q and %q, %v", topicHeld(t, topics, "", "c", "t1"), topicHeld(t, topics, "work", "c", "t1"), err)
	}
}
