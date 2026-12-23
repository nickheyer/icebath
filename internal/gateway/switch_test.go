package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// topicApp is a platform with topic tables enabled in the session store.
const topicApp = "telegram"

// topical creates a Link for topicApp attached to g.
func topical(t *testing.T, g *Gateway) *Link {
	t.Helper()
	link := Detached(g.ctx, g.config, Platform{Name: topicApp, Title: "Topics"}, func(Message) {}, func(error) {}, func(string) {})
	link.host = g
	return link
}

// Verify direct-chat topic bindings, conflict detection, and unbound session queries.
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
		t.Fatal("topic tables missing for app")
	}
	held := func(thread string) *sessions.TopicBinding {
		t.Helper()
		binding, err := topics.Topic(ctx, "default", "7", thread)
		if err != nil {
			t.Fatal(err)
		}
		return binding
	}
	// Do not bind while topics are disabled for the chat.
	if err := link.BindTopics(ctx, Chat{ID: "7"}); err != nil || held("5") != nil {
		t.Fatalf("BindTopics without topics enabled = %+v, err=%v", held("5"), err)
	}
	if err := topics.EnableTopics(ctx, "default", "7", "7", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := link.BindTopics(ctx, Chat{ID: "7"}); err != nil {
		t.Fatal(err)
	}
	if binding := held("5"); binding == nil || binding.Session != first || binding.Mode != sessions.TopicAuto || binding.Key != r.Key {
		t.Fatalf("topic binding = %+v", binding)
	}
	listed, err := link.Unbound(ctx, Person{ID: "7"}, 10)
	if err != nil || len(listed) != 2 || listed[0].ID == first || listed[1].ID == first {
		t.Fatalf("Unbound = %+v, err=%v", listed, err)
	}
	// Re-bind when the route switches sessions.
	r.mu.Lock()
	r.Session = second
	r.mu.Unlock()
	g.topicKept(ctx, cfg, r)
	if binding := held("5"); binding == nil || binding.Session != second {
		t.Fatalf("topic binding after move = %+v", binding)
	}
	// Reject sessions already bound to another topic, while allowing unbound or same-topic sessions.
	if refusal, err := g.topicTaken(ctx, store, other, second); err != nil || !strings.Contains(refusal, "already linked to another topic") {
		t.Fatalf("topicTaken(bound) = %q, err=%v", refusal, err)
	}
	if refusal, err := g.topicTaken(ctx, store, other, spare); err != nil || refusal != "" {
		t.Fatalf("topicTaken(free) = %q, err=%v", refusal, err)
	}
	if refusal, err := g.topicTaken(ctx, store, r, second); err != nil || refusal != "" {
		t.Fatalf("topicTaken(own) = %q, err=%v", refusal, err)
	}
	// TopicRestored marks restored topic bindings.
	if err := g.topicBound(ctx, cfg, r, sessions.TopicRestored); err != nil || held("5").Mode != sessions.TopicRestored {
		t.Fatalf("restored binding = %+v, err=%v", held("5"), err)
	}
	// Deleting a session removes its topic binding.
	if _, err := store.Delete(ctx, second); err != nil {
		t.Fatal(err)
	}
	if binding := held("5"); binding != nil {
		t.Fatalf("deleted session remained bound: %+v", binding)
	}
	if listed, _ := link.Unbound(ctx, Person{ID: "7"}, 1); len(listed) != 1 {
		t.Fatalf("Unbound(limit=1) = %+v", listed)
	}
	// Limit 0 returns empty; negative limit returns all unbound sessions.
	if listed, err := link.Unbound(ctx, Person{ID: "7"}, 0); err != nil || len(listed) != 0 {
		t.Fatalf("Unbound(limit=0) = %+v, err=%v", listed, err)
	}
	all, err := link.Unbound(ctx, Person{ID: "7"}, 100)
	if err != nil || len(all) == 0 {
		t.Fatalf("Unbound(limit=100) = %+v, err=%v", all, err)
	}
	if listed, err := link.Unbound(ctx, Person{ID: "7"}, -1); err != nil || len(listed) != len(all) {
		t.Fatalf("Unbound(limit=-1) = %+v, err=%v, want %+v", listed, err, all)
	}
	if listed, _ := link.Unbound(ctx, Person{}, 10); len(listed) != 0 {
		t.Fatalf("Unbound(empty person) = %+v", listed)
	}
}

// Verify per-platform Record/Records persistence and no-op behavior for hostless links.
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
		t.Fatalf("Records = %v, err=%v", kept, err)
	}
	if kept, err := other.Records(ctx, "topics"); err != nil || len(kept) != 0 {
		t.Fatalf("other app Records = %v, err=%v", kept, err)
	}
	alone := Detached(context.Background(), g.config, Platform{Name: topicApp}, func(Message) {}, func(error) {}, func(string) {})
	if err := alone.Record(ctx, "topics", "7:33", `{}`); err != nil {
		t.Fatal(err)
	}
	if kept, err := alone.Records(ctx, "topics"); err != nil || kept != nil {
		t.Fatalf("hostless Records = %v, err=%v", kept, err)
	}
	if _, ok := alone.Topics(); ok {
		t.Fatal("hostless link unexpectedly returned Topics")
	}
}

// Verify /resume updates compression ancestor peers and adopts subagent task sessions.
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
		t.Fatalf("resumed = %s, reply = %q", got, conn.last())
	}
	key := g.key(link, mine, Person{ID: "u1"})
	for _, id := range []string{tip.GetId(), desk.GetId()} {
		if session, err := store.Get(ctx, id); err != nil || session.GetPeer().GetSessionKey() != key {
			t.Fatalf("%s peer = %+v, err=%v", id, session.GetPeer(), err)
		}
	}
	task, err := store.Create(ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "A task",
		Relation: sessions.RelationSubagent, ParentId: desk.GetId()})
	if err != nil {
		t.Fatal(err)
	}
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+task.GetId())); got != task.GetId() {
		t.Fatalf("resumed = %s, want task session %s", got, task.GetId())
	}
	session, err := store.Get(ctx, task.GetId())
	if err != nil {
		t.Fatal(err)
	}
	var settings map[string]any
	if json.Unmarshal([]byte(session.GetModelConfig()), &settings) != nil || settings[sessions.ChatAdoptedKey] != true {
		t.Fatalf("task session model_config = %s", session.GetModelConfig())
	}
}
