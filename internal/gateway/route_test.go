package gateway

import (
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// Verify that routes recover the latest open session by key, respect reset fences, and open a new session after prior sessions end.
func TestChatsTakeUpTheirSessionAgain(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	key := g.key(link, direct, Person{ID: "u1"})
	forget := func() {
		g.mu.Lock()
		delete(g.routes, key)
		g.mu.Unlock()
	}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	forget()
	if again := talk(t, g, link, wrote(direct, "u1", "still me")); again != first {
		t.Fatalf("resumed session = %s, want %s", again, first)
	}
	second := talk(t, g, link, wrote(direct, "u1", "/new"))
	forget()
	if again := talk(t, g, link, wrote(direct, "u1", "after the reset")); again != second || again == first {
		t.Fatalf("resumed session after reset = %s, want %s", again, second)
	}
	if err := store.End(g.ctx, second, sessions.EndIdle); err != nil {
		t.Fatal(err)
	}
	forget()
	if third := talk(t, g, link, wrote(direct, "u1", "anyone?")); third == first || third == second {
		t.Fatalf("resumed ended session %s", third)
	}
}

// Verify that Replied entries persist across route saves and reloads.
func TestRepliesKeepTheirRows(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	talk(t, g, link, wrote(direct, "u1", "hello"))
	key := g.key(link, direct, Person{ID: "u1"})
	g.mu.Lock()
	r := g.routes[key]
	g.mu.Unlock()
	posts := []replyPost{{ID: "m1", Message: 7}, {ID: "m2", Message: 9}}
	r.mu.Lock()
	r.Replied = posts
	r.mu.Unlock()
	if err := g.save(g.ctx, cfg, r); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	delete(g.routes, key)
	g.mu.Unlock()
	loaded, err := g.load(g.ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(loaded, func(one *route) bool { return one.Key == key })
	if at < 0 || !slices.Equal(loaded[at].Replied, posts) {
		t.Fatalf("reloaded route replies = %v", loaded)
	}
}

// Verify that saving a direct-chat topic route updates its topic binding once topics are enabled.
func TestASavedChatKeepsItsTopicBound(t *testing.T) {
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
	first, second := made("First"), made("Second")
	chat := Chat{ID: "7", Kind: Direct, Thread: "5"}
	r := &route{Key: g.key(link, chat, Person{ID: "7"}), Profile: "default", Platform: topicApp, Chat: chat, User: Person{ID: "7"}, Session: first,
		mu: memlock.New("route")}
	topics, ok := link.Topics()
	if !ok {
		t.Fatal("topic tables are not supported for app")
	}
	held := func() *sessions.TopicBinding {
		t.Helper()
		binding, err := topics.Topic(ctx, "default", "7", "5")
		if err != nil {
			t.Fatal(err)
		}
		return binding
	}
	// Do not bind when topics are disabled, while still saving the route.
	if err := g.save(ctx, cfg, r); err != nil || held() != nil {
		t.Fatalf("save without topics bound %+v, err=%v", held(), err)
	}
	if kept, err := store.Routes(ctx, topicApp); err != nil || kept[r.Key] == "" {
		t.Fatalf("saved routes = %v, err=%v", kept, err)
	}
	if err := topics.EnableTopics(ctx, "default", "7", "7", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := g.save(ctx, cfg, r); err != nil {
		t.Fatal(err)
	}
	if binding := held(); binding == nil || binding.Session != first || binding.Mode != sessions.TopicAuto || binding.Key != r.Key {
		t.Fatalf("topic binding after save = %+v", binding)
	}
	r.mu.Lock()
	r.Session = second
	r.mu.Unlock()
	if err := g.save(ctx, cfg, r); err != nil {
		t.Fatal(err)
	}
	if binding := held(); binding == nil || binding.Session != second {
		t.Fatalf("topic binding after session change = %+v", binding)
	}
}
