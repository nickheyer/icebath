package gateway

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/memlock"
)

// Moving a session to another profile evicts its route, notifies the chat, suppresses stale route writes, and starts a fresh session on next message (defect 7.9).
func TestMovedChatsFindTheirSessionsInTheirOwnProfile(t *testing.T) {
	g, link, _, conn, cfg := routed(t)
	g.sessions.OnMoved(g.Moved)
	if err := os.MkdirAll(cfg.ProfileDir("other"), 0o755); err != nil {
		t.Fatal(err)
	}
	direct, kept := Chat{ID: "u1", Kind: Direct}, Chat{ID: "u2", Kind: Direct}
	moving, staying := talk(t, g, link, wrote(direct, "u1", "hello")), talk(t, g, link, wrote(kept, "u2", "hello"))
	key, stays := g.key(link, direct, Person{ID: "u1"}), g.key(link, kept, Person{ID: "u2"})
	g.mu.Lock()
	r := g.routes[key]
	g.mu.Unlock()
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Move(g.ctx, moving, "other"); err != nil {
		t.Fatal(err)
	}
	g.group.Wait()
	g.mu.Lock()
	_, still := g.routes[key]
	_, other := g.routes[stays]
	g.mu.Unlock()
	if still || !other {
		t.Fatalf("unexpected route presence after move: moved=%t, stayed=%t", still, other)
	}
	if last := conn.last(); !strings.HasPrefix(last, "u1 ") || !strings.Contains(last, "moved to another profile") {
		t.Fatalf("unexpected move notification: %q", last)
	}
	// Late saves of the evicted route must not write back into the source profile.
	if err := g.save(g.ctx, cfg, r); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Routes(g.ctx, link.Platform.Name)
	if err != nil {
		t.Fatal(err)
	}
	if entry, back := entries[key]; back {
		t.Fatalf("evicted route was written back: %s", entry)
	}
	next := talk(t, g, link, wrote(direct, "u1", "again"))
	if next == moving {
		t.Fatal("source chat still routed to moved session")
	}
	if session, err := store.Get(g.ctx, next); err != nil || session.GetProfile() != "default" {
		t.Fatalf("unexpected new session: %+v, %v", session, err)
	}
	if session, err := store.Get(g.ctx, moving); err != nil || session.GetProfile() != "other" {
		t.Fatalf("unexpected moved session: %+v, %v", session, err)
	}
	if again := talk(t, g, link, wrote(kept, "u2", "again")); again != staying {
		t.Fatalf("unmoved chat switched from %s to %s", staying, again)
	}
}

// Moved evicts only the source profile's routes and followers for moved sessions.
func TestMovedForgetsOnlyTheChatsOfTheProfileLeft(t *testing.T) {
	g, link, _, conn, _ := routed(t)
	made := func(profile, chat, session string) *route {
		return &route{Key: profile + "|" + chat, Profile: profile, Platform: link.Platform.Name, Chat: Chat{ID: chat, Kind: Direct},
			User: Person{ID: chat}, Session: session, mu: memlock.New("route")}
	}
	left, stayed, arrived := made("default", "c1", "s1"), made("default", "c2", "s2"), made("other", "c3", "s3")
	var cancelled []string
	g.mu.Lock()
	for _, r := range []*route{left, stayed, arrived} {
		g.routes[r.Key] = r
		g.follows[r.Session] = &follow{link: link, route: r, cancel: func() { cancelled = append(cancelled, r.Session) }}
	}
	g.mu.Unlock()
	g.Moved("default", "default", []string{"s1", "s2"})
	g.Moved("default", "other", nil)
	g.mu.Lock()
	moves, routes := g.moves, len(g.routes)
	g.mu.Unlock()
	if moves != 0 || routes != 3 || len(cancelled) != 0 {
		t.Fatalf("no-op move modified state: moves=%d, routes=%d, cancelled=%v", moves, routes, cancelled)
	}
	g.Moved("default", "other", []string{"s1", "s3"})
	g.group.Wait()
	g.mu.Lock()
	var keys, followed []string
	for key := range g.routes {
		keys = append(keys, key)
	}
	for session := range g.follows {
		followed = append(followed, session)
	}
	moves = g.moves
	g.mu.Unlock()
	slices.Sort(keys)
	slices.Sort(followed)
	if !slices.Equal(keys, []string{stayed.Key, arrived.Key}) || !slices.Equal(followed, []string{"s2", "s3"}) {
		t.Fatalf("unexpected routes %v and follows %v after move", keys, followed)
	}
	if !slices.Equal(cancelled, []string{"s1"}) || moves != 1 {
		t.Fatalf("unexpected cancelled=%v, moves=%d", cancelled, moves)
	}
	if left.moved != "other" || stayed.moved != "" || arrived.moved != "" {
		t.Fatalf("unexpected moved flags: left=%q, stayed=%q, arrived=%q", left.moved, stayed.moved, arrived.moved)
	}
	conn.mu.Lock()
	posted := slices.Clone(conn.posted)
	conn.mu.Unlock()
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c1 ") || !strings.Contains(posted[0], "moved to another profile") {
		t.Fatalf("unexpected notifications: %q", posted)
	}
}

// Hygiene failure streaks follow moved sessions into the target profile namespace while non-namespaced keys remain unchanged.
func TestTheCleanupStreakFollowsAMovedSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "hi"))
	g.mu.Lock()
	r := g.routes[g.key(link, direct, Person{ID: "u1"})]
	g.mu.Unlock()
	if key := r.hygieneKey(); key != r.Key {
		t.Fatalf("hygieneKey = %s, want %s", key, r.Key)
	}
	outside := &route{Key: "room_7", Profile: "default", moved: "other"}
	if key := outside.hygieneKey(); key != "room_7" {
		t.Fatalf("non-namespaced hygieneKey = %s, want room_7", key)
	}
	g.Moved("default", "other", []string{session})
	g.group.Wait()
	carried := sessions.ChatNamespace("other") + strings.TrimPrefix(r.Key, sessions.ChatNamespace("default"))
	if key := r.hygieneKey(); key != carried {
		t.Fatalf("moved hygieneKey = %s, want %s", key, carried)
	}
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	streaks := func() (map[string]int, map[string]int) {
		t.Helper()
		left, err := store.Coordination().HygieneStreaks(g.ctx, sessions.ChatNamespace("default"))
		if err != nil {
			t.Fatal(err)
		}
		moved, err := store.Coordination().HygieneStreaks(g.ctx, sessions.ChatNamespace("other"))
		if err != nil {
			t.Fatal(err)
		}
		return left, moved
	}
	limits := Limits{Ceiling: time.Minute}
	g.shortened(g.ctx, link, r, session, Tidied{Failure: "The summary model refused."}, limits)
	if left, moved := streaks(); len(left) != 0 || moved[carried] != 1 {
		t.Fatalf("unexpected failure streaks: source=%v, target=%v", left, moved)
	}
	g.shortened(g.ctx, link, r, session, Tidied{Stored: true, Messages: 40, Left: 10, Tokens: 90, Remaining: 20}, limits)
	if left, moved := streaks(); len(left) != 0 || len(moved) != 0 {
		t.Fatalf("streaks not cleared after compaction: source=%v, target=%v", left, moved)
	}
}

// racing wraps a store with one-shot callbacks after LatestPeer and Routes reads to simulate concurrent session moves.
type racing struct {
	sessions.Store
	peered, listed func()
}

func (s *racing) Routing() sessions.Routing {
	return racingRouting{Routing: s.Store.Routing(), store: s}
}

func (s *racing) Routes(ctx context.Context, scope string) (map[string]string, error) {
	entries, err := s.Store.Routes(ctx, scope)
	if then := s.listed; then != nil {
		s.listed = nil
		then()
	}
	return entries, err
}

// racingRouting wraps sessions.Routing to inject races after LatestPeer.
type racingRouting struct {
	sessions.Routing
	store *racing
}

func (r racingRouting) LatestPeer(ctx context.Context, profile, surface string, peer *sessionsv1.Peer) (*sessions.RecoveredPeer, error) {
	found, err := r.Routing.LatestPeer(ctx, profile, surface, peer)
	if then := r.store.peered; then != nil {
		r.store.peered = nil
		then()
	}
	return found, err
}

// racer registers a racing store wrapper in sessions.
type racer map[string]sessions.Store

func (r racer) Stores() map[string]sessions.Store { return r }

// movable sets up a routed gateway with an "other" profile directory and wraps its store in a racing store.
func movable(t *testing.T) (*Gateway, *Link, *echo, sessions.Store, *racing) {
	t.Helper()
	g, link, agent, _, cfg := routed(t)
	g.sessions.OnMoved(g.Moved)
	if err := os.MkdirAll(cfg.ProfileDir("other"), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := g.store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	race := &racing{Store: store}
	for name, offered := range g.sessions.Stores() {
		if offered == store {
			g.sessions.Register(racer{name: race})
		}
	}
	if read, err := g.store(cfg); err != nil || read != sessions.Store(race) {
		t.Fatalf("store = %v, %v, want racing wrapper", read, err)
	}
	return g, link, agent, store, race
}

// tracked wraps echo to record Follow calls and run a one-shot callback inside the next Follow.
type tracked struct {
	*echo
	then func()
	seen []string
}

func (a *tracked) Follow(_ context.Context, session string, _ bool) (<-chan Event, error) {
	a.mu.Lock()
	a.seen = append(a.seen, session)
	then := a.then
	a.then = nil
	a.mu.Unlock()
	if then != nil {
		then()
	}
	return nil, nil
}

// follows returns followed session IDs in order.
func (a *tracked) follows() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// next schedules then to run during the next Follow call.
func (a *tracked) next(then func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.then = then
}

// tracking replaces the registered echo agent with a tracked wrapper.
func tracking(g *Gateway, agent *echo) *tracked {
	a := &tracked{echo: agent}
	for i, registrant := range g.Registry.registrants {
		if registrant == Registrant(agent) {
			g.Registry.registrants[i] = a
		}
	}
	return a
}

// sentAfter returns messages sent to agent starting at index mark.
func sentAfter(agent *echo, mark int) []string {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return slices.Clone(agent.sent[mark:])
}

// sentSoFar returns the total number of messages sent to agent.
func sentSoFar(agent *echo) int {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return len(agent.sent)
}

// If a session moves to another profile during peer lookup, the chat retries lookup and opens a new session in its own profile.
func TestAChatThatReadItsSessionAsItMovedReadsItAgain(t *testing.T) {
	g, link, agent, store, race := movable(t)
	direct := Chat{ID: "u1", Kind: Direct}
	moved := talk(t, g, link, wrote(direct, "u1", "hello"))
	key := g.key(link, direct, Person{ID: "u1"})
	// Evict the cached route to force peer lookup on the next message.
	g.mu.Lock()
	delete(g.routes, key)
	g.mu.Unlock()
	race.peered = func() {
		if err := store.Move(g.ctx, moved, "other"); err != nil {
			t.Error(err)
		}
	}
	mark := sentSoFar(agent)
	next := talk(t, g, link, wrote(direct, "u1", "again"))
	g.group.Wait()
	if next == moved {
		t.Fatal("chat routed to moved session during concurrent peer lookup")
	}
	if session, err := store.Get(g.ctx, next); err != nil || session.GetProfile() != "default" {
		t.Fatalf("unexpected new session: %+v, %v", session, err)
	}
	for _, sent := range sentAfter(agent, mark) {
		if strings.HasPrefix(sent, moved+" ") {
			t.Fatalf("message sent to moved session: %q", sent)
		}
	}
	entries, err := store.Routes(g.ctx, link.Platform.Name)
	if err != nil {
		t.Fatal(err)
	}
	kept := &route{}
	if err := json.Unmarshal([]byte(entries[key]), kept); err != nil || kept.Session != next {
		t.Fatalf("stored route = %s, %v, want session %s", entries[key], err, next)
	}
}

// If a session moves to another profile during route loading, load reloads and excludes the moved route.
func TestChatsReadAsTheirSessionMovedAreReadAgain(t *testing.T) {
	g, link, _, store, race := movable(t)
	direct := Chat{ID: "u1", Kind: Direct}
	moved := talk(t, g, link, wrote(direct, "u1", "hello"))
	stayed := talk(t, g, link, wrote(Chat{ID: "u2", Kind: Direct}, "u2", "hello"))
	// Clear in-memory routes to simulate startup loading.
	g.mu.Lock()
	g.routes = map[string]*route{}
	g.mu.Unlock()
	race.listed = func() {
		if err := store.Move(g.ctx, moved, "other"); err != nil {
			t.Error(err)
		}
	}
	loaded, err := g.load(g.ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	g.group.Wait()
	var read []string
	for _, r := range loaded {
		read = append(read, r.Session)
	}
	g.mu.Lock()
	_, still := g.routes[g.key(link, direct, Person{ID: "u1"})]
	g.mu.Unlock()
	if still || slices.Contains(read, moved) || !slices.Equal(read, []string{stayed}) {
		t.Fatalf("loaded sessions %v (still=%t), want only [%s]", read, still, stayed)
	}
}

// Routes evicted by a cross-profile move refuse subsequent Follow calls.
func TestAForgottenChatFollowsItsMovedSessionNoMore(t *testing.T) {
	g, link, agent, _, _ := routed(t)
	tracker := tracking(g, agent)
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "hello"))
	r := kept(t, g, link, wrote(direct, "u1", "hello"))
	if got := tracker.follows(); !slices.Equal(got, []string{session}) {
		t.Fatalf("follows = %v, want [%s]", got, session)
	}
	g.Moved("default", "other", []string{session})
	g.group.Wait()
	g.followed(link, r, true)
	g.followed(link, r, false)
	if got := tracker.follows(); !slices.Equal(got, []string{session}) {
		t.Fatalf("evicted route followed moved session again: %v", got)
	}
	g.mu.Lock()
	_, following := g.follows[session]
	g.mu.Unlock()
	if following || g.Attend("default", session) {
		t.Fatal("gateway still follows moved session")
	}
}

// If a session moves to another profile while preparing an incoming message, the message is rerouted to a new session in the chat's profile.
func TestAMessageWhoseSessionMovedMeanwhileGoesToTheChatsOwnProfile(t *testing.T) {
	g, link, agent, store, _ := movable(t)
	tracker := tracking(g, agent)
	direct := Chat{ID: "u1", Kind: Direct}
	moved := talk(t, g, link, wrote(direct, "u1", "hello"))
	// Trigger the move inside Follow before the message is sent to the agent.
	tracker.next(func() {
		if err := store.Move(g.ctx, moved, "other"); err != nil {
			t.Error(err)
		}
	})
	mark := sentSoFar(agent)
	next := talk(t, g, link, wrote(direct, "u1", "again"))
	g.group.Wait()
	if next == moved {
		t.Fatal("message sent to session that moved to another profile")
	}
	if session, err := store.Get(g.ctx, next); err != nil || session.GetProfile() != "default" {
		t.Fatalf("unexpected new session: %+v, %v", session, err)
	}
	sent := sentAfter(agent, mark)
	if len(sent) != 1 || !strings.HasPrefix(sent[0], next+" ") {
		t.Fatalf("sent = %q, want one message to %s", sent, next)
	}
	if got := tracker.follows(); !slices.Equal(got, []string{moved, moved, next}) {
		t.Fatalf("follows = %v", got)
	}
}
