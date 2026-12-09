package gateway

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// A connection of an app with threads that have names, in chats of one person too when direct says so
type forum struct {
	wire
	direct bool
	// What the app knows the home chat as
	kind string
	// Threads started, names given and where each post went, as lines
	started, renamed, went []string
	refuse                 error
}

func (f *forum) Send(ctx context.Context, chat Chat, message Outgoing) (Sent, error) {
	f.mu.Lock()
	f.went = append(f.went, chat.ID+"/"+chat.Thread)
	f.mu.Unlock()
	return f.wire.Send(ctx, chat, message)
}

func (f *forum) Thread(_ context.Context, chat Chat, under, name string) (Chat, error) {
	if f.refuse != nil {
		return Chat{}, f.refuse
	}
	f.started = append(f.started, chat.ID+" "+under+" "+name)
	chat.Thread, chat.Topic = "t"+strconv.Itoa(len(f.started)), name
	return chat, nil
}

func (f *forum) ThreadsDirect(Chat) bool { return f.direct }

func (f *forum) Rename(_ context.Context, chat Chat, from, to string) error {
	f.renamed = append(f.renamed, chat.ID+"/"+chat.Thread+" "+from+" > "+to)
	return nil
}

func (f *forum) Topic(_ context.Context, chat Chat, name string) (Chat, error) {
	if name == "News" {
		chat.Thread, chat.Topic = "77", name
	}
	return chat, nil
}

func (f *forum) Describe(_ context.Context, id string) (Chat, error) {
	return Chat{ID: id, Kind: f.kind, Title: "Home"}, nil
}

func TestTalksGetThreadsNamedAfterTheirSessions(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	conn := &forum{}
	link.conn = conn
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	// A chat of one person is answered in place unless the app moves its talks into threads
	first := wrote(direct, "u1", "plan my trip")
	root := talk(t, g, link, first)
	if len(conn.started) != 0 {
		t.Fatalf("started %q", conn.started)
	}
	conn.direct = true
	if again := talk(t, g, link, wrote(direct, "u1", "/status")); again != root || len(conn.started) != 0 {
		t.Fatalf("a command started %q in session %s", conn.started, again)
	}
	if talk(t, g, link, first) != root || !slices.Equal(conn.started, []string{"u1 " + first.ID + " plan my trip"}) {
		t.Fatalf("started %q", conn.started)
	}
	g.mu.Lock()
	r := g.routes[g.key(link, Chat{ID: "u1", Kind: Direct, Thread: "t1"}, Person{ID: "u1"})]
	g.mu.Unlock()
	if r == nil || !r.Threaded || r.Titled != "plan my trip" || r.Chat.Topic != "plan my trip" || r.Session == root {
		t.Fatalf("the chat of the thread: %+v", r)
	}
	moved := r.Session
	session, err := store.Get(g.ctx, moved)
	if err != nil || session.GetTitle() != "Test App: Person u1 · plan my trip" || !strings.Contains(session.GetPeer().GetOrigin(), `"chat_topic":"plan my trip"`) {
		t.Fatalf("the session of the thread is titled %q with %s, %v", session.GetTitle(), session.GetPeer().GetOrigin(), err)
	}
	// What is written inside the thread stays there
	inside := wrote(Chat{ID: "u1", Kind: Direct, Thread: "t1"}, "u1", "and the hotel")
	if talk(t, g, link, inside) != moved || len(conn.started) != 1 {
		t.Fatalf("started %q", conn.started)
	}
	// The thread takes the title a model or a user gives its session, once for each title, and none the session only derived
	g.changed(link, store, []string{moved})
	if len(conn.renamed) != 0 {
		t.Fatalf("renamed %q after a derived title", conn.renamed)
	}
	if _, err := store.SetTitle(g.ctx, moved, "Trip to Paris", sessions.TitleLLM); err != nil {
		t.Fatal(err)
	}
	g.changed(link, store, []string{moved})
	g.changed(link, store, nil)
	if !slices.Equal(conn.renamed, []string{"u1/t1 plan my trip > Trip to Paris"}) {
		t.Fatalf("renamed %q", conn.renamed)
	}
	if _, err := store.SetTitle(g.ctx, moved, "Paris in May", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	g.changed(link, store, []string{moved})
	if len(conn.renamed) != 2 || conn.renamed[1] != "u1/t1 Trip to Paris > Paris in May" {
		t.Fatalf("renamed %q", conn.renamed)
	}
	// A thread people started in a chat of several is theirs to name
	if err := cfg.Set(gatewayconfig.AutoThread("testapp"), false); err != nil {
		t.Fatal(err)
	}
	theirs := talk(t, g, link, wrote(Chat{ID: "g1", Kind: Group, Thread: "x9"}, "u1", "hello"))
	if _, err := store.SetTitle(g.ctx, theirs, "Greetings", sessions.TitleLLM); err != nil {
		t.Fatal(err)
	}
	g.changed(link, store, []string{theirs})
	if len(conn.renamed) != 2 {
		t.Fatalf("renamed %q", conn.renamed)
	}
	// An app that starts no thread now has the talk answered where it began
	conn.refuse = errors.New("no topics here")
	if talk(t, g, link, wrote(direct, "u1", "another talk")) != root {
		t.Fatal("a talk whose thread could not be started left its chat")
	}
}

// The name of a thread is text the chat is shown, so every secret in it is masked: the name of the thread a message starts, the title
// of its session it is renamed after, the thread a result is sent to by name, and the thread a session moved to the chat starts in
func TestThreadNamesHaveTheirSecretsMasked(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	conn := &forum{direct: true}
	link.conn = conn
	store, _ := g.store(cfg)
	// The message is known by an id of its own, as an app knows it, rather than by its text
	asked := wrote(Chat{ID: "u1", Kind: Direct}, "u1", "rotate "+postedToken+" today")
	asked.ID = "m1"
	if err := g.converse(g.ctx, link, asked, true, nil); err != nil {
		t.Fatal(err)
	}
	if len(conn.started) != 1 || !strings.HasPrefix(conn.started[0], "u1 m1 rotate ") || !strings.HasSuffix(conn.started[0], " today") {
		t.Fatalf("started %q", conn.started)
	}
	g.mu.Lock()
	r := g.routes[g.key(link, Chat{ID: "u1", Kind: Direct, Thread: "t1"}, Person{ID: "u1"})]
	g.mu.Unlock()
	if r == nil {
		t.Fatal("the message started no thread")
	}
	if _, err := store.SetTitle(g.ctx, r.Session, "Rotating "+postedToken, sessions.TitleLLM); err != nil {
		t.Fatal(err)
	}
	g.changed(link, store, []string{r.Session})
	if len(conn.renamed) != 1 || !strings.Contains(conn.renamed[0], " > Rotating ") {
		t.Fatalf("renamed %q", conn.renamed)
	}
	topics := &namer{}
	link.conn = topics
	if _, err := g.named(g.ctx, link, Chat{ID: "c1", Thread: "Report on " + postedToken}); err != nil {
		t.Fatal(err)
	}
	link.conn = conn
	desk, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Desk " + postedToken})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Home("testapp"), "h1"); err != nil {
		t.Fatal(err)
	}
	conn.kind = Group
	if _, err := g.Handoff(g.ctx, cfg, desk.GetId(), "testapp"); err != nil {
		t.Fatal(err)
	}
	g.handed(g.ctx, link)
	if len(conn.started) != 2 || !strings.HasPrefix(conn.started[1], "h1  Desk ") {
		t.Fatalf("started %q", conn.started)
	}
	names := slices.Concat(conn.started, conn.renamed, topics.did)
	if len(topics.did) != 1 || !strings.HasPrefix(topics.did[0], "topic Report on ") {
		t.Fatalf("the thread a result goes to was looked for as %q", topics.did)
	}
	conn.mu.Lock()
	posted := slices.Clone(conn.posted)
	conn.mu.Unlock()
	if raw := rawRuns(append(names, posted...), postedToken[len("ghp_"):]); len(raw) > 0 {
		t.Fatalf("the chat was shown %q of the token: names %q, posts %q", raw, names, posted)
	}
}

func TestResultsReachThreadsByName(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	conn := &forum{}
	link.conn = conn
	for address, want := range map[string]string{"c1:News": "c1/77", "c1:55": "c1/55", "c1": "c1/"} {
		if err := g.Deliver(g.ctx, cfg, "testapp", address, runner.Delivery{Text: "done", Bare: true}); err != nil {
			t.Fatal(err)
		}
		if got := conn.went[len(conn.went)-1]; got != want {
			t.Errorf("%s was posted in %s, want %s", address, got, want)
		}
	}
}

func TestSessionsHandedOverGetAThread(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	conn := &forum{kind: Group}
	link.conn = conn
	store, _ := g.store(cfg)
	desk, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Desk work"})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Home("testapp"), "h1"); err != nil {
		t.Fatal(err)
	}
	// The session goes on in a thread of the home chat named after it, which everyone there shares
	if _, err := g.Handoff(g.ctx, cfg, desk.GetId(), "testapp"); err != nil {
		t.Fatal(err)
	}
	g.handed(g.ctx, link)
	if !slices.Equal(conn.started, []string{"h1  Desk work"}) || conn.went[len(conn.went)-1] != "h1/t1" {
		t.Fatalf("started %q, posted in %q", conn.started, conn.went)
	}
	if got := talk(t, g, link, wrote(Chat{ID: "h1", Kind: Group, Thread: "t1"}, "u7", "go on")); got != desk.GetId() {
		t.Fatalf("the thread talks to %s", got)
	}
	session, err := store.Get(g.ctx, desk.GetId())
	if err != nil || session.GetPeer().GetThreadId() != "t1" || session.GetPeer().GetChatType() != Group {
		t.Fatalf("the session handed over is of %+v, %v", session.GetPeer(), err)
	}
	// A home chat of several people that gets no thread has no session to give, each person there having their own
	other, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Other work"})
	if err != nil {
		t.Fatal(err)
	}
	conn.refuse = errors.New("no threads here")
	if _, err := g.Handoff(g.ctx, cfg, other.GetId(), "testapp"); err != nil {
		t.Fatal(err)
	}
	g.handed(g.ctx, link)
	if session, _ := store.Get(g.ctx, other.GetId()); session.GetSurface() != "tui" {
		t.Fatalf("the session went to %s", session.GetSurface())
	}
	// With one session for everyone in the chat, it goes on in the chat itself
	if err := cfg.Set(gatewayconfig.GroupPerUser, false); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Handoff(g.ctx, cfg, other.GetId(), "testapp"); err != nil {
		t.Fatal(err)
	}
	g.handed(g.ctx, link)
	if got := talk(t, g, link, wrote(Chat{ID: "h1", Kind: Group}, "u8", "hello")); got != other.GetId() {
		t.Fatalf("the home chat talks to %s", got)
	}
}
