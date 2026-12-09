package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// topicApp is the chat app whose topic tables the session store declares
const topicApp = "telegram"

// topical returns a connection of the host for the chat app with topic tables, beside the one routed connects
func topical(t *testing.T, g *Gateway) *Link {
	t.Helper()
	link := Detached(g.ctx, g.config, Platform{Name: topicApp, Title: "Topics"}, func(Message) {}, func(error) {}, func(string) {})
	link.host = g
	return link
}

// A topic of a direct chat is bound to the session its chat talks to once its person turned topics on there, and follows the chat to
// another session; a session another topic holds is refused, and the store lists the person's sessions no chat holds
func TestTopicsFollowTheirSessions(t *testing.T) {
	g, _, _, _, cfg := routed(t)
	ctx := g.ctx
	store, _ := g.store(cfg)
	link := topical(t, g)
	made := func(title string) string {
		t.Helper()
		session, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: topicApp, Directory: t.TempDir(), Title: title,
			Peer: &sessionsv1.Peer{UserId: "7"}})
		if err != nil {
			t.Fatal(err)
		}
		return session.GetId()
	}
	first, second, spare := made("First"), made("Second"), made("Spare")
	chat := Chat{ID: "7", Kind: Direct, Thread: "5"}
	r := &route{Key: g.key(link, chat, Person{ID: "7"}), Profile: "default", Platform: topicApp, Chat: chat, User: Person{ID: "7"}, Session: first,
		mu: memlock.New("route")}
	other := &route{Key: g.key(link, Chat{ID: "7", Kind: Direct, Thread: "6"}, Person{ID: "7"}), Profile: "default", Platform: topicApp,
		Chat: Chat{ID: "7", Kind: Direct, Thread: "6"}, User: Person{ID: "7"}, mu: memlock.New("route")}
	g.mu.Lock()
	g.routes[r.Key], g.routes[other.Key] = r, other
	g.mu.Unlock()
	topics, ok := link.Topics()
	if !ok {
		t.Fatal("the store keeps no topic tables for the app")
	}
	held := func(thread string) *sessions.TopicBinding {
		t.Helper()
		binding, err := topics.Topic(ctx, "default", "7", thread)
		if err != nil {
			t.Fatal(err)
		}
		return binding
	}
	// Topics the person did not turn on bind nothing
	if err := link.BindTopics(ctx, Chat{ID: "7"}); err != nil || held("5") != nil {
		t.Fatalf("a chat without topics bound %+v, %v", held("5"), err)
	}
	if err := topics.EnableTopics(ctx, "default", "7", "7", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := link.BindTopics(ctx, Chat{ID: "7"}); err != nil {
		t.Fatal(err)
	}
	if binding := held("5"); binding == nil || binding.Session != first || binding.Mode != sessions.TopicAuto || binding.Key != r.Key {
		t.Fatalf("the topic is bound as %+v", binding)
	}
	listed, err := link.Unbound(ctx, Person{ID: "7"}, 10)
	if err != nil || len(listed) != 2 || listed[0].ID == first || listed[1].ID == first {
		t.Fatalf("the unbound sessions are %+v, %v", listed, err)
	}
	// The topic follows its chat to another session, as each save of the chat binds it
	r.mu.Lock()
	r.Session = second
	r.mu.Unlock()
	g.topicKept(ctx, cfg, r)
	if binding := held("5"); binding == nil || binding.Session != second {
		t.Fatalf("after the chat moved the topic is bound as %+v", binding)
	}
	// A topic never takes up the session another topic is bound to, and takes up one no topic holds
	if refusal, err := g.topicTaken(ctx, store, other, second); err != nil || !strings.Contains(refusal, "already linked to another topic") {
		t.Fatalf("taking a bound session answered %q, %v", refusal, err)
	}
	if refusal, err := g.topicTaken(ctx, store, other, spare); err != nil || refusal != "" {
		t.Fatalf("taking a free session answered %q, %v", refusal, err)
	}
	if refusal, err := g.topicTaken(ctx, store, r, second); err != nil || refusal != "" {
		t.Fatalf("the topic bound to the session answered %q, %v", refusal, err)
	}
	// A person who took up an earlier session marks the binding so
	if err := g.topicBound(ctx, cfg, r, sessions.TopicRestored); err != nil || held("5").Mode != sessions.TopicRestored {
		t.Fatalf("restored as %+v, %v", held("5"), err)
	}
	// A deleted session takes its binding with it
	if _, err := store.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	if binding := held("5"); binding != nil {
		t.Fatalf("a deleted session is still bound: %+v", binding)
	}
	if listed, _ := link.Unbound(ctx, Person{ID: "7"}, 1); len(listed) != 1 {
		t.Fatalf("a limit of one lists %+v", listed)
	}
	// A limit of 0 lists none, and a negative limit lists every unbound session, as the store's LIMIT reads it
	if listed, err := link.Unbound(ctx, Person{ID: "7"}, 0); err != nil || len(listed) != 0 {
		t.Fatalf("a limit of 0 lists %+v, %v", listed, err)
	}
	all, err := link.Unbound(ctx, Person{ID: "7"}, 100)
	if err != nil || len(all) == 0 {
		t.Fatalf("the unbound sessions are %+v, %v", all, err)
	}
	if listed, err := link.Unbound(ctx, Person{ID: "7"}, -1); err != nil || len(listed) != len(all) {
		t.Fatalf("a negative limit lists %+v, %v, want %+v", listed, err, all)
	}
	if listed, _ := link.Unbound(ctx, Person{}, 10); len(listed) != 0 {
		t.Fatalf("nobody's sessions are %+v", listed)
	}
}

// A connection keeps its records in the profile's session store, where a later connection of the app reads them; another app keeps its
// own, and a connection without a host keeps none
func TestConnectionRecords(t *testing.T) {
	g, other, _, _, _ := routed(t)
	ctx := g.ctx
	link := topical(t, g)
	if err := link.Record(ctx, "topics", "7:31", `{"name":"News"}`); err != nil {
		t.Fatal(err)
	}
	if err := link.Record(ctx, "topics", "7:32", `{"name":"Reports"}`); err != nil {
		t.Fatal(err)
	}
	if err := link.Record(ctx, "topics", "7:32", ""); err != nil {
		t.Fatal(err)
	}
	again := topical(t, g)
	kept, err := again.Records(ctx, "topics")
	if err != nil || len(kept) != 1 || kept["7:31"] != `{"name":"News"}` {
		t.Fatalf("the next connection reads %v, %v", kept, err)
	}
	if kept, err := other.Records(ctx, "topics"); err != nil || len(kept) != 0 {
		t.Fatalf("another app reads %v, %v", kept, err)
	}
	alone := Detached(context.Background(), g.config, Platform{Name: topicApp}, func(Message) {}, func(error) {}, func(string) {})
	if err := alone.Record(ctx, "topics", "7:33", `{}`); err != nil {
		t.Fatal(err)
	}
	if kept, err := alone.Records(ctx, "topics"); err != nil || kept != nil {
		t.Fatalf("a connection without a host reads %v, %v", kept, err)
	}
	if _, ok := alone.Topics(); ok {
		t.Fatal("a connection without a host has topic tables")
	}
}

// Going back to a session moves the chat onto it whole: a compression ancestor of the session takes the chat's identity too, and a
// session an agent started for a task becomes the chat's own
func TestResumeTakesTheSessionWhole(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	ctx := g.ctx
	store, _ := g.store(cfg)
	mine := Chat{ID: "u1", Kind: Direct}
	talk(t, g, link, wrote(mine, "u1", "hello"))
	if err := cfg.Set(accessconfig.Admins, []string{"testapp:u1"}); err != nil {
		t.Fatal(err)
	}
	desk, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Desk work"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "the start"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(ctx, desk.GetId()); err != nil {
		t.Fatal(err)
	}
	_, _, revision, err := store.TranscriptMark(ctx, desk.GetId())
	if err != nil {
		t.Fatal(err)
	}
	tip, err := store.Continue(ctx, desk.GetId(), revision, &sessionsv1.Session{},
		[]*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "so far", Summary: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+tip.GetId())); got != tip.GetId() {
		t.Fatalf("the chat talks to %s, told %q", got, conn.last())
	}
	key := g.key(link, mine, Person{ID: "u1"})
	for _, id := range []string{tip.GetId(), desk.GetId()} {
		if session, err := store.Get(ctx, id); err != nil || session.GetPeer().GetSessionKey() != key {
			t.Fatalf("%s carries %+v, %v", id, session.GetPeer(), err)
		}
	}
	task, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "A task",
		Relation: sessions.RelationSubagent, ParentId: desk.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+task.GetId())); got != task.GetId() {
		t.Fatalf("the chat talks to %s, not the task's session", got)
	}
	session, err := store.Get(ctx, task.GetId())
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) != nil || settings[sessions.ChatAdoptedKey] != true {
		t.Fatalf("the task's session holds %s", session.GetModelConfig())
	}
}
