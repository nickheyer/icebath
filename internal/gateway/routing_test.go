package gateway

import (
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/gateway/access"
	accessconfig "github.com/nickheyer/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/nickheyer/icebath/v2/internal/gateway/config"
	mediacacheconfig "github.com/nickheyer/icebath/v2/internal/mediacache/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	processes "github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/slash"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// An agent that keeps what chats send it in their sessions and answers each message at once
type echo struct {
	store sessions.Store
	mu    sync.Mutex
	sent  []string
	left  []string
	// approved lists the approval prompt answers that the agent received, and refuse is the error for every answer when it is set
	approved []string
	refuse   error
	// tuned lists the chat rules that sessions received, and answer replaces the echo for the next message when it is set
	tuned  []Tuning
	answer string
	// stopped lists the sessions with a reply that the agent had to stop
	stopped []string
	// last is the most recent message sent to the agent, unchanged
	last Said
	// host is the gateway with the commands that the agent runs, the way the agent runs server commands
	host *Gateway
}

// The last message the agent was sent
func (e *echo) said() Said {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.last
}

func (e *echo) Platforms(*config.Config) []Platform { return nil }

func (e *echo) Send(ctx context.Context, session string, said Said) error {
	if _, err := e.store.Get(ctx, session); err != nil {
		return err
	}
	switch word, rest := command(said.Text); word {
	case "resume", "sessions":
		return e.host.Resume(ctx, e.host.config, session, rest)
	case "voice":
		return e.host.Voice(ctx, e.host.config, session, rest)
	}
	e.mu.Lock()
	e.sent, e.last = append(e.sent, session+" "+said.Text), said
	answer := cmp.Or(e.answer, "You said "+said.Text)
	e.mu.Unlock()
	if err := e.store.Own(ctx, session); err != nil {
		return err
	}
	return e.store.Append(ctx, session, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: said.Text, PlatformId: said.ID},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: answer})
}

func (e *echo) Retract(ctx context.Context, session, id string, reworded map[string]string) error {
	_, err := e.store.Retract(ctx, session, id, "[taken back]", reworded)
	return err
}

func (e *echo) Tune(_ context.Context, _ string, tuning Tuning) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.tuned = append(e.tuned, tuning)
	return nil
}

func (e *echo) Follow(context.Context, string, bool) (<-chan Event, error) { return nil, nil }

func (e *echo) Stop(_ context.Context, session string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.stopped = append(e.stopped, session)
	return nil
}

func (e *echo) Approve(_ context.Context, session, id, choice string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refuse != nil {
		return e.refuse
	}
	e.approved = append(e.approved, session+" "+id+" "+choice)
	return nil
}

func (e *echo) Answer(context.Context, string, string, string, []string) error {
	return nil
}

func (e *echo) Leave(ctx context.Context, left, _, reason string) error {
	e.mu.Lock()
	e.left = append(e.left, left+" "+reason)
	e.mu.Unlock()
	// The agent releases a session this way: it ends the conversation, then gives the session up
	if err := e.store.End(ctx, left, reason); err != nil {
		return err
	}
	return e.store.Disown(ctx, left)
}

func (e *echo) Outgrown(ctx context.Context, left, next string) (Outgrowth, error) {
	if next == "" {
		return Outgrowth{}, nil
	}
	return Outgrowth{}, e.Leave(ctx, left, next, sessions.EndReset)
}

// Hold takes the session up like an agent run
func (e *echo) Hold(ctx context.Context, session string) error {
	return e.store.Own(ctx, session)
}

// Release gives the session up, like the agent after the asking command showed its note
func (e *echo) Release(ctx context.Context, session string) error {
	return e.store.Disown(ctx, session)
}

// Drop gives the session up at once, like the agent
func (e *echo) Drop(ctx context.Context, session string) error {
	return e.store.Disown(ctx, session)
}

// A connection that keeps what is posted through it
type wire struct {
	mu     sync.Mutex
	posted []string
}

func (w *wire) Send(_ context.Context, chat Chat, message Outgoing) (Sent, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.posted = append(w.posted, chat.ID+" "+message.Text)
	return Sent{IDs: []string{"m" + strconv.Itoa(len(w.posted))}}, nil
}

func (w *wire) Close() error { return nil }

// The last thing posted through the connection
func (w *wire) last() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.posted) == 0 {
		return ""
	}
	return w.posted[len(w.posted)-1]
}

// routed returns a host over a session store that belongs to the test, with one app connected for the profile default
func routed(t *testing.T) (*Gateway, *Link, *echo, *wire, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := processes.Join(dir, processes.Process{Purpose: processes.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)
	gatewayconfig.Register(cfg)
	accessconfig.Register(cfg)
	mediacacheconfig.Register(cfg)
	platform := Platform{Name: "testapp", Title: "Test App", Access: access.Shape{Groups: true, Mentions: true}}
	cfg.Register(config.Sections{{Key: gatewayconfig.Platform(platform.Name), Parent: gatewayconfig.Key, Title: platform.Title,
		Settings: slices.Concat(gatewayconfig.Common(platform.Name, platform.Title, gatewayconfig.Has{}),
			access.Settings(gatewayconfig.Platform(platform.Name), platform.Access))}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.Enabled("testapp"), true); err != nil {
		t.Fatal(err)
	}
	store, err := host.Of(cfg)
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{config: cfg, sessions: &host.Registry, access: access.New(cfg), links: map[linkKey]*Link{}, routes: map[string]*route{},
		follows: map[string]*follow{}, mu: memlock.New("gateway")}
	g.Registry.host = g
	g.ctx, g.cancel = context.WithCancel(context.Background())
	agent, conn := &echo{store: store, host: g}, &wire{}
	g.Register(platform)
	g.Register(agent)
	link := Detached(g.ctx, cfg, platform, func(Message) {}, func(error) {}, func(string) {})
	link.host, link.conn = g, conn
	g.links[linkKey{"default", platform.Name}] = link
	t.Cleanup(func() {
		g.cancel()
		// The chats' background work, such as the retry timer a sweep arms, ends before the store it reads closes, as Close has it
		g.group.Wait()
		host.Close()
		cfg.Close()
	})
	return g, link, agent, conn, cfg
}

// A message a user wrote in a chat
func wrote(chat Chat, user, text string) Message {
	return Message{ID: "m" + user + text, Chat: chat, From: Person{ID: user, Name: "Person " + user}, Text: text, Time: time.Now()}
}

// talk returns the session that the message's chat talks to after the host took the message
func talk(t *testing.T, g *Gateway, link *Link, message Message) string {
	t.Helper()
	if err := g.converse(g.ctx, link, message, true, nil); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	r := g.routes[g.key(link, message.Chat, message.From)]
	g.mu.Unlock()
	if r == nil {
		t.Fatalf("no chat is kept for %+v", message.Chat)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Session
}

func TestEachPersonHasTheirSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	group, thread, direct := Chat{ID: "g1", Kind: Group}, Chat{ID: "g1", Kind: Group, Thread: "t1"}, Chat{ID: "u1", Kind: Direct}
	ann, bo := talk(t, g, link, wrote(group, "u1", "hi")), talk(t, g, link, wrote(group, "u2", "hi"))
	if ann == bo || talk(t, g, link, wrote(group, "u1", "again")) != ann {
		t.Fatalf("two people in a chat talk to %s and %s", ann, bo)
	}
	// A thread is one session for everyone in it, unless the profile keeps people apart there too, and a direct chat belongs to its user
	shared := talk(t, g, link, wrote(thread, "u1", "hi"))
	if shared == ann || talk(t, g, link, wrote(thread, "u2", "hi")) != shared {
		t.Fatal("a thread is not one session")
	}
	if err := cfg.Set(gatewayconfig.ThreadPerUser, true); err != nil {
		t.Fatal(err)
	}
	if own := talk(t, g, link, wrote(thread, "u2", "hi")); own == shared {
		t.Fatal("a thread has no session per person")
	}
	if err := cfg.Set(gatewayconfig.GroupPerUser, false); err != nil {
		t.Fatal(err)
	}
	if talk(t, g, link, wrote(group, "u1", "hi")) != talk(t, g, link, wrote(group, "u2", "hi")) {
		t.Fatal("a chat that keeps nobody apart has two sessions")
	}
	mine := talk(t, g, link, wrote(direct, "u1", "hi"))
	store, _ := g.store(cfg)
	if session, err := store.Get(g.ctx, mine); err != nil || session.GetPeer().GetUserId() != "u1" || session.GetSource() != "testapp" {
		t.Fatalf("a direct chat's session: %+v, %v", session.GetPeer(), err)
	}
	if session, err := store.Get(g.ctx, ann); err != nil || session.GetPeer().GetUserId() != "u1" || session.GetPeer().GetChatType() != Group {
		t.Fatalf("a user's session in a group chat: %+v, %v", session.GetPeer(), err)
	}
}

func TestChatsStartOver(t *testing.T) {
	g, link, agent, conn, cfg := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	for _, word := range []string{"/new", " /RESET@testbot "} {
		next := talk(t, g, link, wrote(direct, "u1", word))
		if next == first || !strings.Contains(conn.last(), "starts over in a new session") {
			t.Fatalf("%q kept the session, told %q", word, conn.last())
		}
		first = next
	}
	if len(agent.left) != 2 || !strings.HasSuffix(agent.left[0], " "+sessions.EndReset) {
		t.Fatalf("left %q", agent.left)
	}
	if err := cfg.Set(gatewayconfig.ResetWords, []string{"Start over"}); err != nil {
		t.Fatal(err)
	}
	if talk(t, g, link, wrote(direct, "u1", "/new")) != first || talk(t, g, link, wrote(direct, "u1", "start OVER")) == first {
		t.Fatal("the profile's own words do not start a chat over")
	}
	if !slices.EqualFunc(answers(cfg), access.Answered(), func(one Command, other slash.Command) bool { return one.Name == other.Name }) {
		t.Fatalf("answers %v", answers(cfg))
	}
	// A chat that rested too long starts over automatically and reports the restart. A chat with a session from before the daily restart
	// hour does the same
	g.mu.Lock()
	r := g.routes[g.key(link, direct, Person{ID: "u1"})]
	g.mu.Unlock()
	session := talk(t, g, link, wrote(direct, "u1", "something"))
	if said, err := g.settle(g.ctx, link, r, time.Now().Add(48*time.Hour)); err != nil || said != "" || r.Session != session {
		t.Fatalf("a chat with no limit started over: %q, %v", said, err)
	}
	if err := cfg.Set(gatewayconfig.IdleReset, "2h"); err != nil {
		t.Fatal(err)
	}
	if said, err := g.settle(g.ctx, link, r, time.Now().Add(time.Hour)); err != nil || said != "" {
		t.Fatalf("a chat within its rest started over: %q, %v", said, err)
	}
	said, err := g.settle(g.ctx, link, r, time.Now().Add(3*time.Hour))
	if err != nil || !strings.Contains(said, "Nothing was written here for 3 hours") || r.Session == session {
		t.Fatalf("a chat past its rest: %q, %v", said, err)
	}
	if last := agent.left[len(agent.left)-1]; last != session+" "+sessions.EndIdle {
		t.Fatalf("left %q", last)
	}
	noon := time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local)
	if err := cfg.Set(gatewayconfig.IdleReset, nil); err != nil {
		t.Fatal(err)
	}
	if reason, _ := rested(cfg, noon.Add(-30*time.Hour), noon); reason != "" {
		t.Fatalf("no hour is set, yet %q", reason)
	}
	if err := cfg.Set(gatewayconfig.DailyResetOn, true); err != nil {
		t.Fatal(err)
	}
	for last, want := range map[time.Duration]string{-time.Hour: "", -9 * time.Hour: sessions.EndDaily, -30 * time.Hour: sessions.EndDaily} {
		if reason, _ := rested(cfg, noon.Add(last), noon); reason != want {
			t.Errorf("last written %s before noon: %q, want %q", -last, reason, want)
		}
	}
	// Before the hour of the day, the day before still counts
	if reason, _ := rested(cfg, noon.Add(-10*time.Hour), noon.Add(-9*time.Hour)); reason != "" {
		t.Errorf("at three with the last message at two: %q", reason)
	}
}

// TestChatSessionIDs checks that a chat app session id carries the local second its session started and GatewayHex lowercase hex digits,
// for the first session in a chat and for the new session after the chat starts over
func TestChatSessionIDs(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	const layout = "20060102_150405"
	for _, text := range []string{"hello", "/new"} {
		id := talk(t, g, link, wrote(direct, "u1", text))
		session, err := store.Get(g.ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(id) != len(layout)+1+sessions.GatewayHex || id[len(layout)] != '_' || strings.Trim(id[len(layout)+1:], "0123456789abcdef") != "" ||
			!sessions.KnownID(id) {
			t.Fatalf("after %q the chat session id is %s", text, id)
		}
		// The store keeps a start in float seconds, which can round a start just before a whole second up to that second
		stamp, start := id[:len(layout)], session.GetCreated().AsTime()
		if stamp != start.Local().Format(layout) && (start.Nanosecond() != 0 || stamp != start.Add(-time.Second).Local().Format(layout)) {
			t.Fatalf("the id %s does not carry the start %s", id, start.Local())
		}
	}
}

func TestChatsFollowWhatBecameOfTheirSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	// A session that ended for good elsewhere gives way to a new session. A session that only closed continues, and a deleted session is
	// replaced
	if err := store.Disown(g.ctx, first); err != nil {
		t.Fatal(err)
	}
	if talk(t, g, link, wrote(direct, "u1", "still there?")) != first {
		t.Fatal("a session that closed was left")
	}
	if err := store.End(g.ctx, first, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	second := talk(t, g, link, wrote(direct, "u1", "and now?"))
	if second == first {
		t.Fatal("a session left for good is still talked to")
	}
	if _, err := store.Delete(g.ctx, second); err != nil {
		t.Fatal(err)
	}
	if third := talk(t, g, link, wrote(direct, "u1", "gone?")); third == second || third == first {
		t.Fatal("a deleted session is still talked to")
	}
}

// A chat whose session an orphan repair retired goes on in the session that took the chat's key, which is the session the chat went
// on in while it had no key
func TestChatsFollowTheRepairOfTheirSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	orphan, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "testapp", Directory: t.TempDir(),
		Title: "Went on without a key"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(g.ctx, orphan.GetId()); err != nil {
		t.Fatal(err)
	}
	defer store.Disown(context.Background(), orphan.GetId())
	if err := store.Append(g.ctx, orphan.GetId(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "where were we"}); err != nil {
		t.Fatal(err)
	}
	if took, err := store.Routing().AdoptOrphan(g.ctx, "default", orphan.GetId(), first); err != nil || !took {
		t.Fatalf("AdoptOrphan = %v, %v", took, err)
	}
	if got := talk(t, g, link, wrote(direct, "u1", "still there?")); got != orphan.GetId() {
		t.Fatalf("after the repair the chat talks to %s, want %s", got, orphan.GetId())
	}
}

func TestChatsGoBackToEarlierSessions(t *testing.T) {
	g, link, agent, conn, cfg := routed(t)
	store, _ := g.store(cfg)
	mine, theirs := Chat{ID: "u1", Kind: Direct}, Chat{ID: "u2", Kind: Direct}
	first := talk(t, g, link, wrote(mine, "u1", "the first talk"))
	second := talk(t, g, link, wrote(mine, "u1", "/new"))
	talk(t, g, link, wrote(mine, "u1", "the second talk"))
	other := talk(t, g, link, wrote(theirs, "u2", "someone else"))
	if _, err := store.SetTitle(g.ctx, first, "Trip plans", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	talk(t, g, link, wrote(mine, "u1", "/sessions"))
	listed := conn.last()
	if !strings.Contains(listed, "Trip plans") || !strings.Contains(listed, "the one this chat talks to now") || strings.Count(listed, "\n") != 3 {
		t.Fatalf("listed %q", listed)
	}
	// Back to the earlier session by its title, which opens again and tells the last thing said there
	if got := talk(t, g, link, wrote(mine, "u1", "/resume trip plans")); got != first {
		t.Fatalf("the chat talks to %s, want %s", got, first)
	}
	if told := conn.last(); !strings.Contains(told, "This chat continues in Trip plans.") || !strings.Contains(told, "You said the first talk") {
		t.Fatalf("told %q", told)
	}
	if session, _ := store.Get(g.ctx, first); session.GetEnded() != nil {
		t.Fatal("the session gone back to is still ended")
	}
	if last := agent.left[len(agent.left)-1]; last != second+" "+sessions.EndSwitch {
		t.Fatalf("left %q", last)
	}
	talk(t, g, link, wrote(mine, "u1", "more of the first"))
	if sent := agent.sent[len(agent.sent)-1]; sent != first+" more of the first" {
		t.Fatalf("sent %q", sent)
	}
	// The chat can go back by number too, and never to another chat's session unless an approver asks in their own chat
	for _, refused := range []string{"/resume 9", "/resume " + other, "/resume all"} {
		if got := talk(t, g, link, wrote(mine, "u1", refused)); got != first {
			t.Fatalf("%q moved the chat to %s", refused, got)
		}
	}
	if err := cfg.Set(accessconfig.Admins, []string{"testapp:u1"}); err != nil {
		t.Fatal(err)
	}
	talk(t, g, link, wrote(mine, "u1", "/resume all"))
	if listed := conn.last(); !strings.HasPrefix(listed, "u1 Your sessions") || strings.Count(listed, "\n") < 4 {
		t.Fatalf("an approver was listed %q", listed)
	}
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+other)); got != first || !strings.Contains(conn.last(), "in use in another chat") {
		t.Fatalf("a session another chat talks to was taken: %s, %q", got, conn.last())
	}
	talk(t, g, link, wrote(theirs, "u2", "/new"))
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+other)); got != other {
		t.Fatalf("an approver could not take the session over: %q", conn.last())
	}
	if session, _ := store.Get(g.ctx, other); session.GetPeer().GetChatId() != "u1" || session.GetPeer().GetUserId() != "u1" {
		t.Fatalf("the session taken over is still of %+v", session.GetPeer())
	}
}

func TestSessionsAreHandedToAChatApp(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	store, _ := g.store(cfg)
	desk, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "tui", Directory: t.TempDir(), Title: "Desk work"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(g.ctx, desk.GetId()); err != nil {
		t.Fatal(err)
	}
	if err := store.Append(g.ctx, desk.GetId(), &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "start"},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Half done."}); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"", "nowhere", "testapp"} {
		if said, err := g.Handoff(g.ctx, cfg, desk.GetId(), app); err == nil {
			t.Fatalf("moved to %q without a home chat: %q", app, said)
		}
	}
	if err := cfg.Set(gatewayconfig.Home("testapp"), "u1"); err != nil {
		t.Fatal(err)
	}
	home := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "the chat before"))
	if said, err := g.Handoff(g.ctx, cfg, desk.GetId(), "TestApp"); err != nil || !strings.Contains(said, "Moved to Test App.") {
		t.Fatalf("handoff said %q, %v", said, err)
	}
	g.handed(g.ctx, link)
	g.handed(g.ctx, link)
	if told := conn.last(); told != "u1 This chat continues Desk work, moved here from icebath. The last thing said there:\n\nHalf done." {
		t.Fatalf("the home chat received %q", told)
	}
	if got := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "next step")); got != desk.GetId() || got == home {
		t.Fatalf("the home chat talks to %s", got)
	}
	session, err := store.Get(g.ctx, desk.GetId())
	if err != nil || session.GetSurface() != "testapp" || session.GetSource() != "tui" || session.GetPeer().GetChatId() != "u1" {
		t.Fatalf("the moved session has surface %s, source %s, peer %+v, %v", session.GetSurface(), session.GetSource(), session.GetPeer(), err)
	}
	if said, err := g.Handoff(g.ctx, cfg, desk.GetId(), "testapp"); err == nil {
		t.Fatalf("an app session moved to the same app again: %q", said)
	}
}

func TestChatsAnotherProfileAnswers(t *testing.T) {
	g, link, agent, conn, cfg := routed(t)
	store, _ := g.store(cfg)
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.ProfileRoutes, []any{
		map[string]any{gatewayconfig.RouteProfile: "work", gatewayconfig.RouteChat: "office"},
		map[string]any{gatewayconfig.RouteProfile: "nobody", gatewayconfig.RouteChat: "attic"},
		map[string]any{gatewayconfig.RouteProfile: "default", gatewayconfig.RouteChat: "office", gatewayconfig.RouteUser: "boss"},
		map[string]any{gatewayconfig.RouteProfile: "work", gatewayconfig.RouteApp: "otherapp"},
	}); err != nil {
		t.Fatal(err)
	}
	// The profile that a rule picks answers the chat through the same account, with its own sessions
	office := wrote(Chat{ID: "office", Kind: Group}, "u1", "hello work")
	through := g.routed(link, office)
	if through == link || through.Profile() != "work" || g.routed(link, office) != through {
		t.Fatalf("the chat is handled through %s's connection", through.Profile())
	}
	id := talk(t, g, through, office)
	if session, err := store.Get(g.ctx, id); err != nil || session.GetProfile() != "work" {
		t.Fatalf("the session belongs to %s, %v", session.GetProfile(), err)
	}
	if sent := agent.sent[len(agent.sent)-1]; !strings.HasPrefix(sent, id+" ") || !strings.HasSuffix(sent, "hello work") {
		t.Fatalf("sent %q", sent)
	}
	talk(t, g, through, wrote(Chat{ID: "office", Kind: Group}, "u1", "/new"))
	if told := conn.last(); !strings.HasPrefix(told, "office This chat starts over") {
		t.Fatalf("the chat received %q through the account", told)
	}
	if lent, ok := g.linked("work", "testapp"); !ok || lent != through {
		t.Fatal("the profile that answers has no way to write there")
	}
	if lends := g.lends(link); len(lends) != 1 || lends[0] != through {
		t.Fatalf("lent to %d profiles", len(lends))
	}
	// The rule that names the most wins, and a rule naming a profile that is not there or another app leaves the chat where it is
	for _, own := range []Message{
		wrote(Chat{ID: "office", Kind: Group}, "boss", "mine"),
		wrote(Chat{ID: "attic", Kind: Group}, "u1", "dusty"),
		wrote(Chat{ID: "elsewhere", Kind: Direct}, "u1", "hi"),
	} {
		if g.routed(link, own) != link {
			t.Errorf("a message from %s in %s left the account profile", own.From.ID, own.Chat.ID)
		}
	}
}

// The reply a chat's session was writing reads as cut off from the admission ledger: an input whose turn started and never settled, and
// cut off again once its turn started more than once. A chat noted as cut off as icebath starts again goes on while the reply can be
// picked up, starts over once the reply was cut off again while it was picked up or is too old to pick up, and drops the note once the
// reply settled
func TestCutRepliesAreReadFromTheLedger(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx := g.ctx
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "hello"))
	g.mu.Lock()
	r := g.routes[g.key(link, direct, Person{ID: "u1"})]
	g.mu.Unlock()
	cut := func(what string, want, wantAgain bool) {
		t.Helper()
		got, again, err := cutTurn(ctx, store, session)
		if err != nil || got != want || again != wantAgain {
			t.Fatalf("%s reads as cut %v, again %v: %v", what, got, again, err)
		}
	}
	noted := func(pending, suspended bool) {
		t.Helper()
		r.mu.Lock()
		gotPending, gotSuspended := !r.ResumePending.IsZero(), r.Suspended
		r.mu.Unlock()
		if gotPending != pending || gotSuspended != suspended {
			t.Fatalf("the chat is noted pending %v, suspended %v", gotPending, gotSuspended)
		}
	}
	cut("a session with no input", false, false)
	epoch, live, err := store.Epochs().CurrentEpoch(ctx)
	if err == nil && !live {
		epoch, err = store.Epochs().BeginEpoch(ctx, "gateway")
	}
	if err != nil {
		t.Fatal(err)
	}
	ledger := store.Ledger()
	row, _, err := ledger.Admit(ctx, authority.Input{Epoch: epoch, Principal: authority.PrincipalMessaging.With("testapp"), Session: session,
		Request: "m1", Payload: map[string]any{"text": "write it"}})
	if err != nil {
		t.Fatal(err)
	}
	cut("a queued input", false, false)
	claimed, _, err := ledger.Claim(ctx, epoch, session, nil, authority.HeadAt(row.ID))
	if err != nil || claimed == nil {
		t.Fatalf("the input was not claimed: %v", err)
	}
	cut("a turn that started", true, false)
	if _, err := ledger.MarkUnknown(ctx, claimed.Fence(), row.ID, nil); err != nil {
		t.Fatal(err)
	}
	cut("a turn cut short", true, false)
	// As icebath starts again the chat is noted, and goes on while the reply may still be picked up
	g.interrupted(ctx, link, r)
	noted(true, false)
	r.mu.Lock()
	pending := r.ResumePending
	r.mu.Unlock()
	if reason, said := g.cutOff(ctx, link, r, store, pending.Add(time.Minute)); reason != "" || said != "" {
		t.Fatalf("a chat whose reply may still be picked up starts over: %s, %q", reason, said)
	}
	noted(true, false)
	_, fence, err := ledger.Reclaim(ctx, epoch, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	cut("a turn picked up again", true, true)
	// Cut off again while it was picked up, the chat starts over rather than go round the same failure
	g.interrupted(ctx, link, r)
	noted(true, true)
	if reason, said := g.cutOff(ctx, link, r, store, time.Now()); reason != sessions.EndSuspended || !strings.Contains(said, "cut off again") {
		t.Fatalf("a chat whose reply was cut off again: %s, %q", reason, said)
	}
	noted(false, false)
	// Too old to pick up, the chat starts over too
	stale := time.Now()
	r.mu.Lock()
	r.ResumePending = stale
	r.mu.Unlock()
	reason, said := g.cutOff(ctx, link, r, store, stale.Add(2*time.Hour))
	if reason != sessions.EndResumeExpired || !strings.Contains(said, "too long ago") {
		t.Fatalf("a chat whose reply is too old: %s, %q", reason, said)
	}
	noted(false, false)
	// A reply that settled is no longer cut off, and the note of it goes
	if _, err := ledger.Settle(ctx, fence, row.ID, authority.OutcomeCompleted, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	cut("a settled turn", false, false)
	r.mu.Lock()
	r.ResumePending = time.Now()
	r.mu.Unlock()
	if reason, said := g.cutOff(ctx, link, r, store, time.Now()); reason != "" || said != "" {
		t.Fatalf("a chat whose reply settled starts over: %s, %q", reason, said)
	}
	noted(false, false)
}

func TestStoppingAReplyFromTheApp(t *testing.T) {
	g, link, agent, conn, _ := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "a long question"))
	before := len(conn.posted)
	// The stop button that an app shows beside an active reply stops the reply like the command, and posts nothing in the chat
	if err := g.converse(g.ctx, link, Message{Chat: direct, From: Person{ID: "u1"}, Stop: true}, true, nil); err != nil {
		t.Fatal(err)
	}
	// The command stops the reply at once and then reaches the agent like any command, where the server command with that name runs
	talk(t, g, link, wrote(direct, "u1", "/stop"))
	if !slices.Equal(agent.stopped, []string{session, session}) || len(conn.posted) != before || len(agent.sent) != 2 {
		t.Fatalf("stopped %q, posted %q, sent %q", agent.stopped, conn.posted, agent.sent)
	}
}

func TestWantedOptInPlatformStaysOffUntilEnabled(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	gatewayconfig.Register(cfg)
	const name = "test-optin-zero-config"
	cfg.Register(config.Sections{{
		Key:      gatewayconfig.Platform(name),
		Parent:   gatewayconfig.Key,
		Title:    "OptInApp",
		Settings: gatewayconfig.Common(name, "OptInApp", gatewayconfig.Has{Off: true}),
	}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	platform := Platform{
		Name:  name,
		Title: "OptInApp",
		Ready: func(*config.Config) bool { return true },
	}
	if Wanted(cfg, platform) {
		t.Fatal("opt-in platform with Ready=true should stay off by default")
	}
	if err := cfg.Set(gatewayconfig.Enabled(name), true); err != nil {
		t.Fatal(err)
	}
	if !Wanted(cfg, platform) {
		t.Fatal("opt-in platform should be wanted once explicitly enabled")
	}
}
