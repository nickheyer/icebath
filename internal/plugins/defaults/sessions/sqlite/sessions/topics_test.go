package sessions

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// topicStore opens a store with the sessions, made on the chat app, and returns its topic store for the app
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
		t.Fatal("the store keeps no topic tables for the app that declares them")
	}
	return st, topics
}

// topicHeld returns the session the topic is bound to, empty for none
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

// A chat app has topic tables only where the schema declares both of them
func TestTopicTablesFollowTheSchema(t *testing.T) {
	t.Parallel()
	st, _ := openTestStore(t, t.TempDir())
	for _, platform := range []string{"telegram", "Telegram"} {
		if _, ok := st.Routing().Topics(platform); !ok {
			t.Fatalf("%s has no topic tables", platform)
		}
	}
	for _, platform := range []string{"", "discord", "gateway", "telegram_topic", "telegram; DROP TABLE sessions"} {
		if _, ok := st.Routing().Topics(platform); ok {
			t.Fatalf("%q has topic tables", platform)
		}
	}
}

// The mode of a chat is the enabling user's, keeps its first time on through a disable, and moves to the user who turns it on again.
// Rows keep apart by the profile read through TopicProfile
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
		t.Fatalf("the flags are %v, %v, checked %v", flags, users, checked)
	}
	for user, want := range map[string]bool{"u1": true, "u2": false} {
		if on, err := topics.TopicsOn(ctx, " default ", "c", user); err != nil || on != want {
			t.Fatalf("topics on for %s: %v, %v", user, on, err)
		}
	}
	if err := topics.DisableTopics(ctx, "default", "c", true); err != nil {
		t.Fatal(err)
	}
	if on, _ := topics.TopicsOn(ctx, "default", "c", "u1"); on {
		t.Fatal("topics stay on after they were turned off")
	}
	if err := topics.EnableTopics(ctx, "default", "c", "u2", nil, nil); err != nil {
		t.Fatal(err)
	}
	// Every enable stamps the time the capability was checked, also one that passes no flag, as upstream's enable_topic_mode does
	var again, stamped float64
	if err := readDB(t, st).QueryRowContext(ctx, `SELECT activated_at, topics_enabled, checked_at, updated_at FROM telegram_topic_modes
		WHERE chat_id = 'c'`).Scan(&again, &flags, &checked, &stamped); err != nil {
		t.Fatal(err)
	}
	if again != activated || flags != nil || checked != stamped {
		t.Fatalf("turned on again: first %v, now %v, flags %v, checked %v at %v", activated, again, flags, checked, stamped)
	}
	if on, _ := topics.TopicsOn(ctx, "default", "c", "u1"); on {
		t.Fatal("the mode stays with the user who turned it on first")
	}
	if on, _ := topics.TopicsOn(ctx, "work", "c", "u2"); on {
		t.Fatal("another profile reads the mode of the default profile")
	}
}

// A bind round trips its row, a bind of the same topic keeps its first link time, a session bound elsewhere is refused unless it moves
// within its profile, and an expected session makes the bind a compare and swap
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
		t.Fatalf("the binding is %+v, %v", first, err)
	}
	if found, err := topics.SessionTopic(ctx, "s1"); err != nil || found == nil || *found != *first {
		t.Fatalf("the session's binding is %+v, %v", found, err)
	}
	again := bind("", "c", "t1", "s1")
	again.User, again.Key, again.Mode = "u2", "k2", sessions.TopicRestored
	if ok, err := topics.BindTopic(ctx, again); !ok || err != nil {
		t.Fatal(err)
	}
	refreshed, _ := topics.Topic(ctx, "", "c", "t1")
	if !refreshed.Linked.Equal(first.Linked) || refreshed.User != "u2" || refreshed.Key != "k2" || refreshed.Mode != sessions.TopicRestored {
		t.Fatalf("bound again %+v", refreshed)
	}
	for _, elsewhere := range []sessions.TopicBind{bind("", "c", "t2", "s1"), bind("", "c2", "t1", "s1"), bind("work", "c", "t1", "s1")} {
		_, err := topics.BindTopic(ctx, elsewhere)
		if linked, ok := errors.AsType[*sessions.TopicLinked](err); !ok || linked.Session != "s1" || !errors.Is(err, fault.ErrConflict) {
			t.Fatalf("binding a linked session elsewhere answered %v", err)
		}
	}
	if topicHeld(t, topics, "", "c", "t2") != "" || topicHeld(t, topics, "work", "c", "t1") != "" {
		t.Fatal("a refused bind wrote a binding")
	}
	// A move goes within the profile and drops the old binding in the same write, never across profiles
	moved := bind("", "c", "t2", "s1")
	moved.Move = true
	if ok, err := topics.BindTopic(ctx, moved); !ok || err != nil || topicHeld(t, topics, "", "c", "t1") != "" || topicHeld(t, topics, "", "c", "t2") != "s1" {
		t.Fatalf("moved %v, %v", ok, err)
	}
	moved.Profile = "work"
	if _, err := topics.BindTopic(ctx, moved); !errors.Is(err, fault.ErrConflict) {
		t.Fatalf("a move across profiles answered %v", err)
	}
	// Another session takes a topic, and the session it held is free to bind elsewhere
	if ok, err := topics.BindTopic(ctx, bind("", "c", "t", "s-old")); !ok || err != nil {
		t.Fatal(err)
	}
	if ok, err := topics.BindTopic(ctx, bind("", "c", "t", "s2")); !ok || err != nil || topicHeld(t, topics, "", "c", "t") != "s2" {
		t.Fatalf("rebound %v, %v", ok, err)
	}
	if found, _ := topics.SessionTopic(ctx, "s-old"); found != nil {
		t.Fatalf("the session a topic left is still bound: %+v", found)
	}
	// The compare and swap reads the topic as it is: another session, or none, writes nothing
	swap := bind("", "c", "t", "s-new")
	swap.Expected = "s-old"
	if ok, err := topics.BindTopic(ctx, swap); ok || err != nil || topicHeld(t, topics, "", "c", "t") != "s2" {
		t.Fatalf("a stale swap answered %v, %v", ok, err)
	}
	swap.Expected = "s2"
	if ok, err := topics.BindTopic(ctx, swap); !ok || err != nil || topicHeld(t, topics, "", "c", "t") != "s-new" {
		t.Fatalf("a current swap answered %v, %v", ok, err)
	}
	cleared := bind("", "c", "t9", "s3")
	cleared.Expected = "s0"
	if ok, err := topics.BindTopic(ctx, cleared); ok || err != nil || topicHeld(t, topics, "", "c", "t9") != "" {
		t.Fatalf("a swap of a topic with no binding answered %v, %v", ok, err)
	}
	// A session the store does not have is refused as not found, and nothing is written
	if _, err := topics.BindTopic(ctx, bind("", "c", "t8", "ghost")); !errors.Is(err, sessions.ErrNotFound) || topicHeld(t, topics, "", "c", "t8") != "" {
		t.Fatalf("a bind of a missing session answered %v", err)
	}
}

// The bindings of a chat list the most recently bound first, scoped by profile and chat, and a delete of a session drops its binding
func TestTopicBindingsListAndCascade(t *testing.T) {
	t.Parallel()
	st, topics := topicStore(t, "s1", "s2", "s3")
	ctx := t.Context()
	for _, each := range [][3]string{{"c", "t1", "s1"}, {"other", "t2", "s2"}, {"c", "t3", "s3"}} {
		if _, err := topics.BindTopic(ctx, sessions.TopicBind{Chat: each[0], Thread: each[1], User: "u", Key: "k", Session: each[2]}); err != nil {
			t.Fatal(err)
		}
	}
	// The bindings are dated apart, t3 the later, so the rebind of t1 is what moves it to the front
	if err := st.write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE telegram_topic_bindings SET updated_at = CASE thread_id WHEN 't3' THEN 200 ELSE 100 END,
			linked_at = CASE thread_id WHEN 't3' THEN 200 ELSE 100 END`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if listed, _ := topics.ChatTopics(ctx, "", "c"); len(listed) != 2 || listed[0].Thread != "t3" {
		t.Fatalf("the chat's topics before the rebind are %+v", listed)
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
		t.Fatalf("the chat's topics are %v", threads)
	}
	if listed, _ := topics.ChatTopics(ctx, "work", "c"); len(listed) != 0 {
		t.Fatalf("another profile lists %+v", listed)
	}
	if _, err := st.Delete(ctx, "s3"); err != nil {
		t.Fatal(err)
	}
	if topicHeld(t, topics, "", "c", "t3") != "" {
		t.Fatal("a deleted session keeps its topic binding")
	}
	if found, _ := topics.SessionTopic(ctx, "s3"); found != nil {
		t.Fatalf("a deleted session's binding: %+v", found)
	}
}

// A renamed profile takes its topic modes and bindings along, and each binding whose session key lies in the old chat namespace takes
// the new one. A chat or a topic that the new name keeps already refuses the rename with nothing moved. A purged profile leaves no mode
// and no binding kept under its name or in its chat namespace, and the rows of other profiles stay (upstream test_rekey_profile_state,
// test_purge_profile_state)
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
		t.Fatalf("the renamed profile keeps topics off: %v, %v", on, err)
	}
	if on, _ := topics.TopicsOn(ctx, "old", "c", "c"); on {
		t.Fatal("the old name keeps topics on after the rename")
	}
	if moved := held("new", "c", "t1"); moved == nil || moved.Session != "s1" || moved.Key != namespace("new")+"telegram:dm:c:t1" {
		t.Fatalf("the renamed binding is %+v", moved)
	}
	if kept := held("other", "c", "t2"); kept == nil || kept.Key != namespace("new")+"telegram:dm:c:t2" {
		t.Fatalf("the binding in the old namespace is %+v", kept)
	}
	if untouched := held("other", "d", "t3"); untouched == nil || untouched.Key != namespace("other")+"telegram:dm:d:t3" {
		t.Fatalf("a binding of another namespace is %+v", untouched)
	}
	// A chat the new name keeps topics for refuses the rename, and so does a topic it binds, and nothing moves
	if err := topics.EnableTopics(ctx, "old", "c", "c", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := rekey("old", "new"); err == nil || !strings.Contains(err.Error(), `the chat "c"`) {
		t.Fatalf("a rename onto a chat the new name keeps answered %v", err)
	}
	if on, _ := topics.TopicsOn(ctx, "old", "c", "c"); !on {
		t.Fatal("a refused rename moved the mode")
	}
	fencedExec(t, st, `DELETE FROM telegram_topic_modes WHERE profile = 'old'`)
	if _, err := topics.BindTopic(ctx, sessions.TopicBind{Profile: "old", Chat: "c", Thread: "t1", User: "c", Key: "k", Session: "s4"}); err != nil {
		t.Fatal(err)
	}
	if err := rekey("old", "new"); err == nil || !strings.Contains(err.Error(), `the topic "t1"`) {
		t.Fatalf("a rename onto a topic the new name binds answered %v", err)
	}
	if left := held("old", "c", "t1"); left == nil || left.Session != "s4" {
		t.Fatalf("a refused rename moved the binding: %+v", left)
	}
	if err := st.write(ctx, func(tx *sql.Tx) error { return purgeTopics(ctx, tx, "new") }); err != nil {
		t.Fatal(err)
	}
	if on, _ := topics.TopicsOn(ctx, "new", "c", "c"); on {
		t.Fatal("the purged profile keeps topics on")
	}
	if held("new", "c", "t1") != nil || held("other", "c", "t2") != nil {
		t.Fatal("a binding of the purged profile or of its chat namespace stays")
	}
	if held("other", "d", "t3") == nil || held("old", "c", "t1") == nil {
		t.Fatal("the purge took a binding of another profile")
	}
}

// Deleting a topic's binding leaves the chat's other bindings, and deleting its last turns topics off for the chat. Turning topics off
// with clear deletes the chat's bindings of the profile alone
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
		t.Fatal("topics went off with bindings left")
	}
	if n, err := topics.DeleteTopic(ctx, "", "c", "t2"); n != 1 || err != nil {
		t.Fatalf("deleted %d, %v", n, err)
	}
	if on, _ := topics.TopicsOn(ctx, "", "c", "c"); on {
		t.Fatal("topics stay on after the chat's last binding went")
	}
	if err := topics.EnableTopics(ctx, "", "c", "c", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := topics.BindTopic(ctx, sessions.TopicBind{Chat: "c", Thread: "t1", User: "c", Key: "k", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := topics.DisableTopics(ctx, "", "c", false); err != nil || topicHeld(t, topics, "", "c", "t1") != "s1" {
		t.Fatalf("turning topics off without clear dropped a binding: %v", err)
	}
	if err := topics.DisableTopics(ctx, "", "c", true); err != nil || topicHeld(t, topics, "", "c", "t1") != "" || topicHeld(t, topics, "work", "c", "t1") != "s3" {
		t.Fatalf("clear left %q and %q, %v", topicHeld(t, topics, "", "c", "t1"), topicHeld(t, topics, "work", "c", "t1"), err)
	}
}
