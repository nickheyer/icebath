package gateway

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway/access"
	accessconfig "github.com/lotekrelay/icebath/v2/internal/gateway/access/config"
	gatewayconfig "github.com/lotekrelay/icebath/v2/internal/gateway/config"
	mediacacheconfig "github.com/lotekrelay/icebath/v2/internal/mediacache/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	processes "github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// echo is a test agent that records incoming messages and writes immediate echo replies.
type echo struct {
	store sessions.Store
	mu    sync.Mutex
	sent  []string
	left  []string
	// approved records approval responses; refuse injects an error when non-nil.
	approved []string
	refuse   error
	// tuned records applied chat rules; answer overrides the default echo reply when non-empty.
	tuned  []Tuning
	answer string
	// Recorded session IDs passed to Stop, and an optional injected Stop error
	stopped []string
	stopErr error
	// last holds the most recent Said payload sent to the agent.
	last Said
	// host is the gateway under test for handling server commands.
	host *Gateway
}

// said returns the most recent message sent to the agent.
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
	if e.stopErr != nil {
		return e.stopErr
	}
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
	// End the session and release ownership.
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

// Hold acquires session ownership like an active agent turn.
func (e *echo) Hold(ctx context.Context, session string) error {
	return e.store.Own(ctx, session)
}

// Release disowns the session after a command finishes.
func (e *echo) Release(ctx context.Context, session string) error {
	return e.store.Disown(ctx, session)
}

// Drop disowns the session immediately.
func (e *echo) Drop(ctx context.Context, session string) error {
	return e.store.Disown(ctx, session)
}

// wire is a test connection that records posted messages.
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

// last returns the most recently posted message.
func (w *wire) last() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.posted) == 0 {
		return ""
	}
	return w.posted[len(w.posted)-1]
}

// routed returns a Gateway with an isolated session store and one connected test platform.
func routed(t *testing.T) (*Gateway, *Link, *echo, *wire, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := processes.Join(dir, processes.Process{Purpose: processes.AsEmbedded})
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
	masks := redact.New()
	masks.Declaring(cfg.CredentialShapes)
	masks.Refresh()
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
	// The chat app has no home chat, and the tip that says so once after a chat's first reply is not what these tests post.
	if err := cfg.Set(gatewayconfig.HomeTipped("testapp"), true); err != nil {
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
		// Wait for background tasks (such as retry timers) before closing the store.
		g.group.Wait()
		host.Close()
		cfg.Close()
		redact.New().Refresh()
	})
	return g, link, agent, conn, cfg
}

// wrote builds an inbound user Message.
func wrote(chat Chat, user, text string) Message {
	return Message{ID: "m" + user + text, Chat: chat, From: Person{ID: user, Name: "Person " + user}, Text: text, Time: time.Now()}
}

// talk delivers message to g and returns the route's active session ID.
func talk(t *testing.T, g *Gateway, link *Link, message Message) string {
	t.Helper()
	if err := g.converse(g.ctx, link, message, true, nil); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	r := g.routes[g.key(link, message.Chat, message.From)]
	g.mu.Unlock()
	if r == nil {
		t.Fatalf("missing route for %+v", message.Chat)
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
		t.Fatalf("unexpected group sessions %s and %s", ann, bo)
	}
	// Threads share one session unless ThreadPerUser is enabled; direct chats belong to their single user.
	shared := talk(t, g, link, wrote(thread, "u1", "hi"))
	if shared == ann || talk(t, g, link, wrote(thread, "u2", "hi")) != shared {
		t.Fatal("thread did not share a single session")
	}
	if err := cfg.Set(gatewayconfig.ThreadPerUser, true); err != nil {
		t.Fatal(err)
	}
	if own := talk(t, g, link, wrote(thread, "u2", "hi")); own == shared {
		t.Fatal("ThreadPerUser did not isolate thread session per user")
	}
	if err := cfg.Set(gatewayconfig.GroupPerUser, false); err != nil {
		t.Fatal(err)
	}
	if talk(t, g, link, wrote(group, "u1", "hi")) != talk(t, g, link, wrote(group, "u2", "hi")) {
		t.Fatal("GroupPerUser=false created separate sessions")
	}
	mine := talk(t, g, link, wrote(direct, "u1", "hi"))
	store, _ := g.store(cfg)
	if session, err := store.Get(g.ctx, mine); err != nil || session.GetPeer().GetUserId() != "u1" || session.GetSource() != "testapp" {
		t.Fatalf("direct session peer = %+v, err=%v", session.GetPeer(), err)
	}
	if session, err := store.Get(g.ctx, ann); err != nil || session.GetPeer().GetUserId() != "u1" || session.GetPeer().GetChatType() != Group {
		t.Fatalf("group user session peer = %+v, err=%v", session.GetPeer(), err)
	}
}

func TestChatsStartOver(t *testing.T) {
	g, link, agent, conn, cfg := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	for _, word := range []string{"/new", " /RESET@testbot "} {
		next := talk(t, g, link, wrote(direct, "u1", word))
		if next == first || !strings.Contains(conn.last(), "Started a new session") {
			t.Fatalf("%q did not reset session, reply = %q", word, conn.last())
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
		t.Fatal("custom ResetWords did not override default reset commands")
	}
	if !slices.EqualFunc(answers(cfg), access.Answered(), func(one Command, other slash.Command) bool { return one.Name == other.Name }) {
		t.Fatalf("answers %v", answers(cfg))
	}
	// Idle and daily resets rotate the session automatically and return a user notice.
	g.mu.Lock()
	r := g.routes[g.key(link, direct, Person{ID: "u1"})]
	g.mu.Unlock()
	session := talk(t, g, link, wrote(direct, "u1", "something"))
	if said, err := g.settle(g.ctx, link, r, time.Now().Add(48*time.Hour)); err != nil || said != "" || r.Session != session {
		t.Fatalf("unexpected reset without idle limit: %q, %v", said, err)
	}
	if err := cfg.Set(gatewayconfig.IdleReset, "2h"); err != nil {
		t.Fatal(err)
	}
	if said, err := g.settle(g.ctx, link, r, time.Now().Add(time.Hour)); err != nil || said != "" {
		t.Fatalf("unexpected reset within idle limit: %q, %v", said, err)
	}
	said, err := g.settle(g.ctx, link, r, time.Now().Add(3*time.Hour))
	if err != nil || !strings.Contains(said, "This chat has been idle for 3 hours") || r.Session == session {
		t.Fatalf("idle reset returned %q, %v", said, err)
	}
	if last := agent.left[len(agent.left)-1]; last != session+" "+sessions.EndIdle {
		t.Fatalf("left %q", last)
	}
	noon := time.Date(2026, 11, 29, 12, 0, 0, 0, time.Local)
	if err := cfg.Set(gatewayconfig.IdleReset, nil); err != nil {
		t.Fatal(err)
	}
	if reason, _ := rested(cfg, noon.Add(-30*time.Hour), noon); reason != "" {
		t.Fatalf("unexpected daily reset when disabled: %q", reason)
	}
	if err := cfg.Set(gatewayconfig.DailyResetOn, true); err != nil {
		t.Fatal(err)
	}
	for last, want := range map[time.Duration]string{-time.Hour: "", -9 * time.Hour: sessions.EndDaily, -30 * time.Hour: sessions.EndDaily} {
		if reason, _ := rested(cfg, noon.Add(last), noon); reason != want {
			t.Errorf("rested(%s before noon) = %q, want %q", -last, reason, want)
		}
	}
	// Before the reset hour, yesterday's reset boundary still applies.
	if reason, _ := rested(cfg, noon.Add(-10*time.Hour), noon.Add(-9*time.Hour)); reason != "" {
		t.Errorf("unexpected reset before daily reset hour: %q", reason)
	}
}

// TestChatSessionIDs checks that gateway session IDs use the local timestamp and GatewayHex lowercase hex digits.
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
			t.Fatalf("after %q session id = %s", text, id)
		}
		// The store persists created timestamps in float seconds, which can round up to the next second.
		stamp, start := id[:len(layout)], session.GetCreated().AsTime()
		if stamp != start.Local().Format(layout) && (start.Nanosecond() != 0 || stamp != start.Add(-time.Second).Local().Format(layout)) {
			t.Fatalf("id %s does not match start time %s", id, start.Local())
		}
	}
}

func TestChatsFollowWhatBecameOfTheirSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	// Disowned sessions stay bound; ended or deleted sessions rotate to a new session.
	if err := store.Disown(g.ctx, first); err != nil {
		t.Fatal(err)
	}
	if talk(t, g, link, wrote(direct, "u1", "still there?")) != first {
		t.Fatal("disowned session was rotated")
	}
	if err := store.End(g.ctx, first, sessions.EndNewSession); err != nil {
		t.Fatal(err)
	}
	second := talk(t, g, link, wrote(direct, "u1", "and now?"))
	if second == first {
		t.Fatal("ended session was reused")
	}
	if _, err := store.Delete(g.ctx, second); err != nil {
		t.Fatal(err)
	}
	if third := talk(t, g, link, wrote(direct, "u1", "gone?")); third == second || third == first {
		t.Fatal("deleted session was reused")
	}
}

// Verify that routes follow sessions superseded by orphan repair.
func TestChatsFollowTheRepairOfTheirSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	direct := Chat{ID: "u1", Kind: Direct}
	first := talk(t, g, link, wrote(direct, "u1", "hello"))
	orphan, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "testapp", Directory: t.TempDir(),
		Title: "Orphan continuation"})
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
		t.Fatalf("after repair route uses %s, want %s", got, orphan.GetId())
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
	// The listing holds this chat's two sessions, the current one bulleted and the other numbered, and nothing of the other chat.
	rows := 0
	for _, line := range strings.Split(listed, "\n") {
		if strings.HasPrefix(line, "• ") || strings.HasPrefix(line, "1. ") || strings.HasPrefix(line, "2. ") {
			rows++
		}
	}
	if !strings.Contains(listed, "Trip plans") || !strings.Contains(listed, "(current)") || rows != 2 || strings.Contains(listed, other) {
		t.Fatalf("listed %q", listed)
	}
	// Resume by title; the session reopens and displays its last reply.
	if got := talk(t, g, link, wrote(mine, "u1", "/resume trip plans")); got != first {
		t.Fatalf("resumed %s, want %s", got, first)
	}
	if told := conn.last(); !strings.Contains(told, "Resumed Trip plans.") || !strings.Contains(told, "You said the first talk") {
		t.Fatalf("resume reply = %q", told)
	}
	if session, _ := store.Get(g.ctx, first); session.GetEnded() != nil {
		t.Fatal("resumed session is still ended")
	}
	if last := agent.left[len(agent.left)-1]; last != second+" "+sessions.EndSwitch {
		t.Fatalf("left %q", last)
	}
	talk(t, g, link, wrote(mine, "u1", "more of the first"))
	if sent := agent.sent[len(agent.sent)-1]; sent != first+" more of the first" {
		t.Fatalf("sent %q", sent)
	}
	// Non-approvers cannot resume other chats' sessions; approvers can use /resume all in direct chats.
	for _, refused := range []string{"/resume 9", "/resume " + other, "/resume all"} {
		if got := talk(t, g, link, wrote(mine, "u1", refused)); got != first {
			t.Fatalf("%q switched session to %s", refused, got)
		}
	}
	if err := cfg.Set(accessconfig.Admins, []string{"testapp:u1"}); err != nil {
		t.Fatal(err)
	}
	talk(t, g, link, wrote(mine, "u1", "/resume all"))
	if listed := conn.last(); !strings.HasPrefix(listed, "u1 ") || !strings.Contains(listed, "Your sessions") || strings.Count(listed, "\n") < 4 {
		t.Fatalf("approver session list = %q", listed)
	}
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+other)); got != first || !strings.Contains(conn.last(), "in use in another chat") {
		t.Fatalf("resumed in-use session: %s, %q", got, conn.last())
	}
	talk(t, g, link, wrote(theirs, "u2", "/new"))
	if got := talk(t, g, link, wrote(mine, "u1", "/resume all "+other)); got != other {
		t.Fatalf("approver failed to resume free session: %q", conn.last())
	}
	if session, _ := store.Get(g.ctx, other); session.GetPeer().GetChatId() != "u1" || session.GetPeer().GetUserId() != "u1" {
		t.Fatalf("taken-over session peer = %+v", session.GetPeer())
	}
}

// A caller no chat is linked to reads /resume the way a chat does: the listing words list, numbers pick a listed row, search finds
// sessions, and full adds untitled ones, while an ID or a title still names the session its client opens.
func TestResumeApartReadsTheChatListingWords(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	store, _ := g.store(cfg)
	first := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "the first talk"))
	second := talk(t, g, link, wrote(Chat{ID: "u2", Kind: Direct}, "u2", "the second talk"))
	untitled := talk(t, g, link, wrote(Chat{ID: "u3", Kind: Direct}, "u3", "the third talk"))
	if _, err := store.SetTitle(g.ctx, first, "Trip plans", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetTitle(g.ctx, second, "Garden notes", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetTitle(g.ctx, untitled, "", sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	for _, word := range []string{"", "all", "list", "--all"} {
		said, found, err := g.ResumeApart(g.ctx, cfg, second, word)
		if err != nil || found != "" {
			t.Fatalf("ResumeApart(%q) = %q, %q, %v, want a listing", word, said, found, err)
		}
		if !strings.Contains(said, "1. Trip plans ("+first+")") || !strings.Contains(said, "- Garden notes ("+second+")") ||
			strings.Contains(said, untitled) {
			t.Fatalf("ResumeApart(%q) listed %q, want Trip plans numbered, Garden notes as this session, and no untitled session", word, said)
		}
	}
	if said, _, err := g.ResumeApart(g.ctx, cfg, second, "full"); err != nil || !strings.Contains(said, untitled) {
		t.Fatalf("ResumeApart(full) = %q, %v, want the untitled session listed", said, err)
	}
	if said, found, err := g.ResumeApart(g.ctx, cfg, second, "1"); err != nil || found != first {
		t.Fatalf("ResumeApart(1) = %q, %q, %v, want %s", said, found, err, first)
	}
	if _, _, err := g.ResumeApart(g.ctx, cfg, second, "2"); err == nil {
		t.Fatal("ResumeApart(2) found a session past the one numbered row")
	}
	if _, found, err := g.ResumeApart(g.ctx, cfg, second, "full 1"); err != nil || found != untitled {
		t.Fatalf("ResumeApart(full 1) found %q, %v, want the newest session %s", found, err, untitled)
	}
	if said, found, err := g.ResumeApart(g.ctx, cfg, second, "search garden"); err != nil || found != "" ||
		!strings.Contains(said, second) || strings.Contains(said, first) {
		t.Fatalf("ResumeApart(search garden) = %q, %q, %v, want only Garden notes listed", said, found, err)
	}
	if _, found, err := g.ResumeApart(g.ctx, cfg, second, "trip plans"); err != nil || found != first {
		t.Fatalf("ResumeApart(trip plans) found %q, %v, want %s", found, err, first)
	}
	if _, found, err := g.ResumeApart(g.ctx, cfg, second, untitled); err != nil || found != untitled {
		t.Fatalf("ResumeApart(%s) found %q, %v", untitled, found, err)
	}
	if _, _, err := g.ResumeApart(g.ctx, cfg, second, "nothing like this"); err == nil {
		t.Fatal("ResumeApart found a session for a title nobody has")
	}
	// A session run inside other work, such as a task board worker's, is neither listed nor offered to complete /resume.
	worker, err := store.Create(g.ctx, &sessionsv1.Session{Profile: "default", Source: "kanban", Directory: t.TempDir(), Title: "Board work"})
	if err != nil {
		t.Fatal(err)
	}
	if said, _, err := g.ResumeApart(g.ctx, cfg, second, "full"); err != nil || strings.Contains(said, worker.GetId()) {
		t.Fatalf("ResumeApart(full) = %q, %v, want the board worker's session left out", said, err)
	}
	offered, err := g.Resumable(g.ctx, cfg, "")
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(offered, func(one Resumable) bool { return one.ID == worker.GetId() }) ||
		!slices.ContainsFunc(offered, func(one Resumable) bool { return one.ID == first }) {
		t.Fatalf("Resumable offered %+v, want Trip plans and not the board worker's session", offered)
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
			t.Fatalf("handoff succeeded to %q without home chat: %q", app, said)
		}
	}
	if err := cfg.Set(gatewayconfig.Home("testapp"), "u1"); err != nil {
		t.Fatal(err)
	}
	home := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "the chat before"))
	if said, err := g.Handoff(g.ctx, cfg, desk.GetId(), "TestApp"); err != nil || !strings.Contains(said, "Moved to Test App.") {
		t.Fatalf("handoff returned %q, %v", said, err)
	}
	g.handed(g.ctx, link)
	g.handed(g.ctx, link)
	if told := conn.last(); told != "u1 This chat continues Desk work, moved here from icebath. Last reply:\n\nHalf done." {
		t.Fatalf("home chat received %q", told)
	}
	if got := talk(t, g, link, wrote(Chat{ID: "u1", Kind: Direct}, "u1", "next step")); got != desk.GetId() || got == home {
		t.Fatalf("home chat session = %s", got)
	}
	session, err := store.Get(g.ctx, desk.GetId())
	if err != nil || session.GetSurface() != "testapp" || session.GetSource() != "tui" || session.GetPeer().GetChatId() != "u1" {
		t.Fatalf("handed-off session surface=%s source=%s peer=%+v err=%v", session.GetSurface(), session.GetSource(), session.GetPeer(), err)
	}
	if said, err := g.Handoff(g.ctx, cfg, desk.GetId(), "testapp"); err == nil {
		t.Fatalf("handoff succeeded twice to same app: %q", said)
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
	// Matching profile routes use the target profile's settings and sessions via the shared account.
	office := wrote(Chat{ID: "office", Kind: Group}, "u1", "hello work")
	through := g.routed(link, office)
	if through == link || through.Profile() != "work" || g.routed(link, office) != through {
		t.Fatalf("routed profile = %s", through.Profile())
	}
	id := talk(t, g, through, office)
	if session, err := store.Get(g.ctx, id); err != nil || session.GetProfile() != "work" {
		t.Fatalf("session profile = %s, err=%v", session.GetProfile(), err)
	}
	if sent := agent.sent[len(agent.sent)-1]; !strings.HasPrefix(sent, id+" ") || !strings.HasSuffix(sent, "hello work") {
		t.Fatalf("sent %q", sent)
	}
	talk(t, g, through, wrote(Chat{ID: "office", Kind: Group}, "u1", "/new"))
	if told := conn.last(); !strings.HasPrefix(told, "office Started a new session") {
		t.Fatalf("office reply = %q", told)
	}
	if lent, ok := g.linked("work", "testapp"); !ok || lent != through {
		t.Fatal("routed profile missing linked connection")
	}
	if lends := g.lends(link); len(lends) != 1 || lends[0] != through {
		t.Fatalf("lends count = %d", len(lends))
	}
	// Most specific rule wins; rules naming missing profiles or other apps fall back to the account profile.
	for _, own := range []Message{
		wrote(Chat{ID: "office", Kind: Group}, "boss", "mine"),
		wrote(Chat{ID: "attic", Kind: Group}, "u1", "dusty"),
		wrote(Chat{ID: "elsewhere", Kind: Direct}, "u1", "hi"),
	} {
		if g.routed(link, own) != link {
			t.Errorf("message from %s in %s unexpectedly left account profile", own.From.ID, own.Chat.ID)
		}
	}
}

// Verify interrupted-turn detection from the admission ledger and recovery/expiry handling.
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
		got, tries, err := cutTurn(ctx, store, session)
		// A second attempt at the turn is the one that failed again.
		again := tries > 1
		if err != nil || got != want || again != wantAgain {
			t.Fatalf("%s: cut=%v again=%v err=%v", what, got, again, err)
		}
	}
	noted := func(pending, suspended bool) {
		t.Helper()
		r.mu.Lock()
		gotPending, gotSuspended := !r.ResumePending.IsZero(), r.Suspended
		r.mu.Unlock()
		if gotPending != pending || gotSuspended != suspended {
			t.Fatalf("route state pending=%v suspended=%v", gotPending, gotSuspended)
		}
	}
	cut("session with no input", false, false)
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
	cut("queued input", false, false)
	claimed, _, err := ledger.Claim(ctx, epoch, session, nil, authority.HeadAt(row.ID))
	if err != nil || claimed == nil {
		t.Fatalf("claim failed: %v", err)
	}
	cut("started turn", true, false)
	if _, err := ledger.MarkUnknown(ctx, claimed.Fence(), row.ID, nil); err != nil {
		t.Fatal(err)
	}
	cut("interrupted turn", true, false)
	// Record the interruption on startup; keep the session while recovery is fresh.
	g.interrupted(ctx, link, r)
	noted(true, false)
	r.mu.Lock()
	pending := r.ResumePending
	r.mu.Unlock()
	if reason, said := g.cutOff(ctx, link, r, store, pending.Add(time.Minute)); reason != "" || said != "" {
		t.Fatalf("unexpected reset while fresh: %s, %q", reason, said)
	}
	noted(true, false)
	_, fence, err := ledger.Reclaim(ctx, epoch, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	cut("reclaimed turn", true, true)
	// Reset if interrupted a second time during recovery.
	g.interrupted(ctx, link, r)
	noted(true, true)
	if reason, said := g.cutOff(ctx, link, r, store, time.Now()); reason != sessions.EndSuspended || !strings.Contains(said, "interrupted again") {
		t.Fatalf("suspended reset = %s, %q", reason, said)
	}
	noted(false, false)
	// Reset if the recovery window expired.
	stale := time.Now()
	r.mu.Lock()
	r.ResumePending = stale
	r.mu.Unlock()
	reason, said := g.cutOff(ctx, link, r, store, stale.Add(2*time.Hour))
	if reason != sessions.EndResumeExpired || !strings.Contains(said, "expired before recovery") {
		t.Fatalf("expired reset = %s, %q", reason, said)
	}
	noted(false, false)
	// Clear pending state once the turn finishes.
	if _, err := ledger.Settle(ctx, fence, row.ID, authority.OutcomeCompleted, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	cut("settled turn", false, false)
	r.mu.Lock()
	r.ResumePending = time.Now()
	r.mu.Unlock()
	if reason, said := g.cutOff(ctx, link, r, store, time.Now()); reason != "" || said != "" {
		t.Fatalf("unexpected reset after settle: %s, %q", reason, said)
	}
	noted(false, false)
}

func TestStoppingAReplyFromTheApp(t *testing.T) {
	g, link, agent, conn, _ := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "a long question"))
	before := len(conn.posted)
	// Stop messages halt the active turn without posting to the chat.
	if err := g.converse(g.ctx, link, Message{Chat: direct, From: Person{ID: "u1"}, Stop: true}, true, nil); err != nil {
		t.Fatal(err)
	}
	// /stop stops the active turn immediately and still forwards the command to the agent.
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

type cardWire struct {
	wire
	asked []string
}

func (c *cardWire) CodeCard(_ context.Context, _, _, author string, ask browser.CodeAsk) error {
	c.mu.Lock()
	c.asked = append(c.asked, author)
	c.mu.Unlock()
	ask.Submit("654321")
	return nil
}

func TestTurnOwnershipCodeCardsAndAwaitingReplies(t *testing.T) {
	g, link, agent, _, cfg := routed(t)
	conn := &cardWire{}
	link.conn = conn
	codeCfg := config.New(t.TempDir())
	t.Cleanup(func() { codeCfg.Close() })
	codes := browser.New(codeCfg, nil).Codes()
	g.Coding(codes)

	if err := cfg.Set(gatewayconfig.GroupPerUser, false); err != nil {
		t.Fatal(err)
	}
	group := Chat{ID: "g1", Kind: Group}
	session := talk(t, g, link, wrote(group, "u1", "start"))
	r := kept(t, g, link, wrote(group, "u1", "start"))
	f := &follow{link: link, route: r}

	// Ends the opening turn and verifies Idle clears Asked and starter before an unasked turn.
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Turn: true, Answers: "mu1start"})
	if got, err := codes.Ask(g.ctx, "default", session, "example.com", "SMS"); err != nil || got != "654321" ||
		!slices.Equal(conn.asked, []string{"u1"}) {
		t.Fatalf("first code card = (%q, %v), asked=%v", got, err, conn.asked)
	}
	g.heard(g.ctx, f, Event{Idle: true})
	r.mu.Lock()
	cleared := r.Asked == "" && r.starter.ID == ""
	r.mu.Unlock()
	if !cleared {
		t.Fatalf("Idle left Asked=%q starter=%+v", r.Asked, r.starter)
	}
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Turn: true, Unasked: true})
	if codes.Offered("default", session) {
		t.Fatal("unasked turn offered a code card from stale r.User")
	}
	g.heard(g.ctx, f, Event{Idle: true})

	// Queues three human senders and verifies code cards bind to the answered message, steer withdraws cross-sender cards without dropping
	// remaining r.Awaiting counts, and r.Active advances on every human turn completion.
	conn.asked = nil
	t0 := time.Now().Add(-time.Hour)
	r.personSeen(t0)
	if _, fresh := g.asked(g.ctx, link, r, agent, "m1", replyNeeded, false, false, true); !fresh {
		t.Fatal("expected m1 to be fresh")
	}
	r.mu.Lock()
	r.User = Person{ID: "u1", Name: "Ann"}
	r.Waiters[len(r.Waiters)-1].From = r.User
	r.starter = r.User
	r.mu.Unlock()

	g.heard(g.ctx, f, Event{Busy: true})
	// While m1 runs, u2 and u3 queue m2 and m3, advancing r.User to u3 without hijacking m1's code card.
	for _, pair := range [][2]string{{"u2", "m2"}, {"u3", "m3"}} {
		r.personSeen(t0.Add(time.Minute))
		r.mu.Lock()
		r.User = Person{ID: pair[0], Name: pair[0]}
		r.mu.Unlock()
		if _, fresh := g.asked(g.ctx, link, r, agent, pair[1], replyNeeded, false, false, true); !fresh {
			t.Fatalf("expected %s to be fresh", pair[1])
		}
	}
	g.heard(g.ctx, f, Event{Turn: true, Answers: "m1"})
	if got, err := codes.Ask(g.ctx, "default", session, "example.com", "SMS"); err != nil || got != "654321" ||
		!slices.Equal(conn.asked, []string{"u1"}) {
		t.Fatalf("m1 code card = (%q, %v), asked=%v", got, err, conn.asked)
	}
	// u2 steers m2 into m1 while m3 remains queued: card withdraws because two senders share the turn, r.Active advances, and m3 still waits.
	beforeSteer := r.Active
	g.heard(g.ctx, f, Event{Taken: TakenSteered})
	if codes.Offered("default", session) {
		t.Fatal("cross-sender steer left u1's code card active")
	}
	r.mu.Lock()
	afterSteer, leftAwaiting := r.Active, r.Awaiting
	r.mu.Unlock()
	if !afterSteer.After(beforeSteer) || leftAwaiting != 1 {
		t.Fatalf("after steer: Active=%v (was %v), Awaiting=%d", afterSteer, beforeSteer, leftAwaiting)
	}
	// m3 begins right behind m1 via Next=true, offers a code card bound to u3, and advances r.Active again on Idle.
	time.Sleep(2 * time.Millisecond)
	g.heard(g.ctx, f, Event{Turn: true, Next: true, Answers: "m3"})
	if got, err := codes.Ask(g.ctx, "default", session, "example.com", "SMS"); err != nil || got != "654321" ||
		!slices.Equal(conn.asked, []string{"u1", "u3"}) {
		t.Fatalf("m3 code card = (%q, %v), asked=%v", got, err, conn.asked)
	}
	beforeIdle := r.Active
	time.Sleep(2 * time.Millisecond)
	g.heard(g.ctx, f, Event{Idle: true})
	r.mu.Lock()
	afterIdle, finalAwaiting := r.Active, r.Awaiting
	r.mu.Unlock()
	if !afterIdle.After(beforeIdle) || finalAwaiting != 0 {
		t.Fatalf("after m3 Idle: Active=%v (was %v), Awaiting=%d", afterIdle, beforeIdle, finalAwaiting)
	}

	// While a peer bot turn is running, a queued human message must not overwrite starter so answersBot stays true for the bot reply.
	r.mu.Lock()
	r.User = Person{ID: "b1", Name: "PeerBot", Bot: true}
	r.mu.Unlock()
	g.asked(g.ctx, link, r, agent, "mb1", replyNeeded, false, false, false)
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Turn: true, Answers: "mb1"})
	r.mu.Lock()
	r.User = Person{ID: "u1", Name: "Ann"}
	r.mu.Unlock()
	g.asked(g.ctx, link, r, agent, "mu1late", replyNeeded, false, false, true)
	if !r.answersBot() || codes.Offered("default", session) {
		t.Fatalf("queued human message hijacked running bot turn: answersBot=%v offered=%v", r.answersBot(), codes.Offered("default", session))
	}
	g.heard(g.ctx, f, Event{Idle: true})
	// Clears the promoted rule from mu1late before testing unnamed command turns and stale Current waiters.
	r.mu.Lock()
	r.strayed()
	r.mu.Unlock()

	// An unnamed turn (Answers == "") for a turn-submitting command keeps Asked, offers the sender's code card, and advances r.Active.
	conn.asked = nil
	r.personSeen(t0.Add(2 * time.Minute))
	r.mu.Lock()
	r.User = Person{ID: "u2", Name: "Bo"}
	r.mu.Unlock()
	g.asked(g.ctx, link, r, agent, "mcmd", replyNeeded, false, false, true)
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Turn: true, Answers: ""})
	if got, err := codes.Ask(g.ctx, "default", session, "example.com", "SMS"); err != nil || got != "654321" ||
		!slices.Equal(conn.asked, []string{"u2"}) {
		t.Fatalf("unnamed command code card = (%q, %v), asked=%v", got, err, conn.asked)
	}
	r.mu.Lock()
	cmdAsked := r.Asked
	r.mu.Unlock()
	if cmdAsked != "mcmd" {
		t.Fatalf("unnamed command turn overwrote Asked=%q, want mcmd", cmdAsked)
	}
	beforeCmdIdle := r.Active
	time.Sleep(2 * time.Millisecond)
	g.heard(g.ctx, f, Event{Idle: true})
	r.mu.Lock()
	afterCmdIdle, cmdAwaiting := r.Active, r.Awaiting
	r.mu.Unlock()
	if !afterCmdIdle.After(beforeCmdIdle) || cmdAwaiting != 0 {
		t.Fatalf("after unnamed command Idle: Active=%v (was %v), Awaiting=%d", afterCmdIdle, beforeCmdIdle, cmdAwaiting)
	}

	// A stale Current human waiter from a synchronous command followed by a non-human turn leaves r.Awaiting at 0 without moving r.Active.
	staleAt := time.Now().Add(-30 * time.Minute)
	r.personSeen(staleAt)
	r.mu.Lock()
	r.User = Person{ID: "u1", Name: "Ann"}
	r.mu.Unlock()
	g.asked(g.ctx, link, r, agent, "mstatus", replyNeeded, false, false, true)
	r.mu.Lock()
	r.User = Person{ID: "b1", Name: "PeerBot", Bot: true}
	r.mu.Unlock()
	g.asked(g.ctx, link, r, agent, "mbot2", replyNeeded, false, false, false)
	g.heard(g.ctx, f, Event{Busy: true})
	g.heard(g.ctx, f, Event{Turn: true, Answers: "mbot2"})
	g.heard(g.ctx, f, Event{Idle: true})
	r.mu.Lock()
	afterBotActive, afterBotAwaiting := r.Active, r.Awaiting
	r.mu.Unlock()
	if !afterBotActive.Equal(staleAt) || afterBotAwaiting != 0 {
		t.Fatalf("after non-human turn displacing stale Current waiter: Active=%v (want %v), Awaiting=%d",
			afterBotActive, staleAt, afterBotAwaiting)
	}
}

func TestUnwoundReleasesOnlyHeldLocks(t *testing.T) {
	g, link, _, _, _ := routed(t)
	chat1, chat2 := Chat{ID: "u1", Kind: Direct}, Chat{ID: "u2", Kind: Direct}
	talk(t, g, link, wrote(chat1, "u1", "one"))
	talk(t, g, link, wrote(chat2, "u2", "two"))
	r1 := kept(t, g, link, wrote(chat1, "u1", "one"))
	r2 := kept(t, g, link, wrote(chat2, "u2", "two"))

	locked := make(chan struct{})
	release := make(chan struct{})
	done := make(chan struct{})
	go func() {
		r2.mu.Lock()
		close(locked)
		<-release
		r2.mu.Unlock()
		close(done)
	}()
	<-locked

	g.mu.Lock()
	r1.mu.Lock()
	g.unwound(r1)
	if g.mu.Locked() || r1.mu.Locked() {
		t.Fatalf("unwound left current goroutine locks held: g.mu=%v r1.mu=%v", g.mu.Locked(), r1.mu.Locked())
	}
	if !r2.mu.Locked() {
		t.Fatal("unwound unlocked r2.mu held by another goroutine")
	}
	close(release)
	<-done
}

func TestBranchPersonalStopDropsAndMuteBounds(t *testing.T) {
	g, link, agent, _, cfg := routed(t)
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(gatewayconfig.ThreadPerUser, true); err != nil {
		t.Fatal(err)
	}
	group := Chat{ID: "g1", Kind: Group}
	parent := talk(t, g, link, wrote(group, "u1", "root"))
	branched, err := store.Branch(g.ctx, &sessionsv1.BranchRequest{Id: parent, Title: "Side", Profile: "default"})
	if err != nil {
		t.Fatal(err)
	}
	thread := Chat{ID: "g1", Kind: Group, Thread: "t9", Topic: "Side"}
	from := Person{ID: "u1", Name: "Ann"}
	if err := g.branchInto(g.ctx, link, store, thread, from, branched); err != nil {
		t.Fatal(err)
	}
	r := kept(t, g, link, Message{Chat: thread, From: from})
	r.mu.Lock()
	isPersonal := r.Personal
	r.mu.Unlock()
	if !isPersonal {
		t.Fatal("branchInto left Personal=false with GroupPerUser and ThreadPerUser enabled")
	}

	// Stop messages and /stop drop a held burst only after agent.Stop succeeds.
	direct := Chat{ID: "u1", Kind: Direct}
	talk(t, g, link, wrote(direct, "u1", "busy"))
	agent.mu.Lock()
	agent.stopErr = errors.New("stop failed")
	agent.mu.Unlock()
	for _, msg := range []Message{
		{Chat: direct, From: from, Stop: true, held: &heldBurst{burst: wrote(direct, "u1", "queued")}},
		{ID: "mstop", Chat: direct, From: from, Text: "/stop", held: &heldBurst{burst: wrote(direct, "u1", "queued")}},
	} {
		if err := g.converse(g.ctx, link, msg, true, nil); err == nil || msg.held.dropped {
			t.Fatalf("failed Stop dropped held burst: err=%v dropped=%v", err, msg.held.dropped)
		}
	}
	agent.mu.Lock()
	agent.stopErr = nil
	agent.mu.Unlock()
	okStop := Message{Chat: direct, From: from, Stop: true, held: &heldBurst{burst: wrote(direct, "u1", "queued")}}
	if err := g.converse(g.ctx, link, okStop, true, nil); err != nil || !okStop.held.dropped {
		t.Fatalf("successful Stop: err=%v dropped=%v", err, okStop.held.dropped)
	}

	// muteLasting accepts up to 366 days and rejects larger or int64-overflowing values.
	if got, ok := muteLasting("366d"); !ok || got != 366*24*time.Hour {
		t.Fatalf("muteLasting(366d) = (%v, %v)", got, ok)
	}
	for _, huge := range []string{"367d", "200000d", "999999999999m"} {
		if got, ok := muteLasting(huge); ok || got != 0 {
			t.Fatalf("muteLasting(%q) = (%v, %v), want invalid", huge, got, ok)
		}
	}
}

func TestWarnHomesReachesBorrowedProfileRoutes(t *testing.T) {
	g, _, _, conn, cfg := routed(t)
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o755); err != nil {
		t.Fatal(err)
	}
	platform := Platform{
		Name:   "credapp",
		Title:  "Cred App",
		Access: access.Shape{Groups: true, Mentions: true},
		Ready:  func(c *config.Config) bool { return c.Profile() == "default" },
	}
	section := gatewayconfig.Platform(platform.Name)
	cfg.Register(config.Sections{{Key: section, Parent: gatewayconfig.Key, Title: platform.Title,
		Settings: slices.Concat(gatewayconfig.Common(platform.Name, platform.Title, gatewayconfig.Has{}),
			access.Settings(section, platform.Access))}})
	g.Register(platform)
	parent := Detached(g.ctx, cfg, platform, func(Message) {}, func(error) {}, func(string) {})
	parent.host, parent.conn = g, conn
	g.mu.Lock()
	g.links[linkKey{"default", platform.Name}] = parent
	g.mu.Unlock()

	if err := cfg.Set(gatewayconfig.ProfileRoutes, []any{
		map[string]any{gatewayconfig.RouteProfile: "work", gatewayconfig.RouteApp: platform.Name, gatewayconfig.RouteChat: "office"},
	}); err != nil {
		t.Fatal(err)
	}
	workCfg := cfg.In("work")
	if Wanted(workCfg, platform) {
		t.Fatal("borrowing profile without credentials should have Wanted=false")
	}
	// Creates the borrowed child link via g.routed and configures the borrowed home chat on work.
	borrowed := g.routed(parent, wrote(Chat{ID: "office", Kind: Group}, "u1", "hi"))
	if borrowed == parent || borrowed.Profile() != "work" {
		t.Fatalf("expected borrowed work link, got %s", borrowed.Profile())
	}
	if err := workCfg.Set(gatewayconfig.Home(platform.Name), "office"); err != nil {
		t.Fatal(err)
	}
	before := len(conn.posted)
	if !g.WarnHomes(g.ctx, workCfg, "cron store degraded") || len(conn.posted) != before+1 || conn.last() != "office cron store degraded" {
		t.Fatalf("WarnHomes over borrowed link: posted=%q", conn.posted[before:])
	}
	// Per-profile LeafQuietWarnings suppresses posting on the borrowing profile while reporting handled=true.
	if err := workCfg.Set(gatewayconfig.Display(platform.Name, gatewayconfig.LeafQuietWarnings), true); err != nil {
		t.Fatal(err)
	}
	before = len(conn.posted)
	if !g.WarnHomes(g.ctx, workCfg, "cron store recovered") || len(conn.posted) != before {
		t.Fatalf("WarnHomes with LeafQuietWarnings=true posted=%q", conn.posted[before:])
	}
	// A home chat not routed to the borrowing profile is skipped.
	if err := workCfg.Set(gatewayconfig.Display(platform.Name, gatewayconfig.LeafQuietWarnings), false); err != nil {
		t.Fatal(err)
	}
	if err := workCfg.Set(gatewayconfig.Home(platform.Name), "unborrowed"); err != nil {
		t.Fatal(err)
	}
	if g.WarnHomes(g.ctx, workCfg, "cron store degraded") || len(conn.posted) != before {
		t.Fatalf("WarnHomes posted to unborrowed chat: %q", conn.posted[before:])
	}
}

// TestSavedMessageIsJudgedAgainWhereItCameIn verifies that a message saved before a restart is admitted again by the access settings
// of the profile whose chat app received it, whatever the settings of another profile say.
func TestSavedMessageIsJudgedAgainWhereItCameIn(t *testing.T) {
	g, _, _, _, cfg := routed(t)
	if err := os.MkdirAll(cfg.ProfileDir("work"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(accessconfig.AllowedUsers, []string{"u1"}); err != nil {
		t.Fatal(err)
	}
	if err := cfg.In("work").Set(accessconfig.AllowedUsers, []string{"u2"}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		intake, user string
		want         bool
	}{
		{"default", "u1", true},
		{"", "u1", true},
		{"default", "u2", false},
		{"work", "u1", false},
		{"work", "u2", true},
	} {
		from := Person{ID: c.user, Name: "Person " + c.user, Roles: []string{"admins"}}
		if got := g.Readmits(g.ctx, c.intake, "testapp", Chat{ID: c.user, Kind: Direct}, from); got != c.want {
			t.Errorf("Readmits(intake %q, user %s) = %t, want %t", c.intake, c.user, got, c.want)
		}
	}
}
