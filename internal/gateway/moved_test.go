package gateway

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/memlock"
)

// A chat whose session moved to another profile is forgotten and told so, a late save of it writes nothing back into the profile the
// session left, and its next message goes on in a session of its own profile, while a chat whose session stayed keeps it (defect 7.9)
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
		t.Fatalf("after the move the host keeps the moved chat %t and the other chat %t", still, other)
	}
	if last := conn.last(); !strings.HasPrefix(last, "u1 ") || !strings.Contains(last, "moved to another profile") {
		t.Fatalf("the chat of the moved session was told %q", last)
	}
	// A save of the forgotten chat that was under way writes no route of the profile left into the moved session
	if err := g.save(g.ctx, cfg, r); err != nil {
		t.Fatal(err)
	}
	entries, err := store.Routes(g.ctx, link.Platform.Name)
	if err != nil {
		t.Fatal(err)
	}
	if entry, back := entries[key]; back {
		t.Fatalf("the route the move carried away was written back: %s", entry)
	}
	next := talk(t, g, link, wrote(direct, "u1", "again"))
	if next == moving {
		t.Fatal("the chat of the profile left still talks to the moved session")
	}
	if session, err := store.Get(g.ctx, next); err != nil || session.GetProfile() != "default" {
		t.Fatalf("the chat goes on in %+v, %v", session, err)
	}
	if session, err := store.Get(g.ctx, moving); err != nil || session.GetProfile() != "other" {
		t.Fatalf("the moved session reads %+v, %v", session, err)
	}
	if again := talk(t, g, link, wrote(kept, "u2", "again")); again != staying {
		t.Fatalf("the chat whose session stayed went from %s to %s", staying, again)
	}
}

// Only the chats of the profile left that talk to a moved session are forgotten and stop following it: a chat of that profile talking to
// a session that stayed, and a chat of the profile the session moved to, keep their routes and their followers. A move that keeps the
// sessions on their profile, or moves none, forgets nothing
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
		t.Fatalf("a move that left no profile counted %d moves, kept %d routes and stopped %v", moves, routes, cancelled)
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
		t.Fatalf("after the move the host keeps the chats %v and follows %v", keys, followed)
	}
	if !slices.Equal(cancelled, []string{"s1"}) || moves != 1 {
		t.Fatalf("the move stopped following %v and counted %d moves", cancelled, moves)
	}
	if left.moved != "other" || stayed.moved != "" || arrived.moved != "" {
		t.Fatalf("moved: the chat left %q, the chat that stayed %q, the chat of the profile moved to %q", left.moved, stayed.moved,
			arrived.moved)
	}
	conn.mu.Lock()
	posted := slices.Clone(conn.posted)
	conn.mu.Unlock()
	if len(posted) != 1 || !strings.HasPrefix(posted[0], "c1 ") || !strings.Contains(posted[0], "moved to another profile") {
		t.Fatalf("the chats were told %q", posted)
	}
}

// A cleanup that ends after the chat's session moved to another profile counts its failure, and forgets the failures once it shortened
// the session, under the chat key in the namespace of that profile, where the move carried the streak, and never under the key of the
// chat it left. A chat whose session stayed, and a key outside the namespace of the chat's profile, keep their own key
func TestTheCleanupStreakFollowsAMovedSession(t *testing.T) {
	g, link, _, _, cfg := routed(t)
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "hi"))
	g.mu.Lock()
	r := g.routes[g.key(link, direct, Person{ID: "u1"})]
	g.mu.Unlock()
	if key := r.hygieneKey(); key != r.Key {
		t.Fatalf("the streak of a chat whose session stayed is kept under %s, want %s", key, r.Key)
	}
	outside := &route{Key: "room_7", Profile: "default", moved: "other"}
	if key := outside.hygieneKey(); key != "room_7" {
		t.Fatalf("the streak of a key in no profile namespace is kept under %s", key)
	}
	g.Moved("default", "other", []string{session})
	g.group.Wait()
	carried := sessions.ChatNamespace("other") + strings.TrimPrefix(r.Key, sessions.ChatNamespace("default"))
	if key := r.hygieneKey(); key != carried {
		t.Fatalf("the streak of the moved session is kept under %s, want %s", key, carried)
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
		t.Fatalf("a failed cleanup of the moved session counted %v in the profile left and %v in the profile moved to", left, moved)
	}
	g.shortened(g.ctx, link, r, session, Tidied{Stored: true, Messages: 40, Left: 10, Tokens: 90, Remaining: 20}, limits)
	if left, moved := streaks(); len(left) != 0 || len(moved) != 0 {
		t.Fatalf("a cleanup that shortened the moved session left %v in the profile left and %v in the profile moved to", left, moved)
	}
}

// racing is the store of the host, which runs a function once right after it read the peer of a chat, and another once right after it
// read the chats of an app, the way a move of a session to another profile that commits right then finds the chat read already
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

// racingRouting is the routing facet of a racing store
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

// racer offers a racing store to the sessions host under the name of the store it wraps, in its place
type racer map[string]sessions.Store

func (r racer) Stores() map[string]sessions.Store { return r }

// movable returns a host from routed that hears of sessions moved to the profile other, which exists, with the store of the host and the
// racing store the host reads through in its place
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
		t.Fatalf("the host reads through %v, %v", read, err)
	}
	return g, link, agent, store, race
}

// tracked is the agent of the host, which records each session a chat follows, and runs then once, inside the first follow after then
// was set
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

// follows returns the sessions chats followed, in order
func (a *tracked) follows() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.seen)
}

// next has the next follow run then
func (a *tracked) next(then func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.then = then
}

// tracking puts a tracked agent in the place of the echo that routed registered
func tracking(g *Gateway, agent *echo) *tracked {
	a := &tracked{echo: agent}
	for i, registrant := range g.Registry.registrants {
		if registrant == Registrant(agent) {
			g.Registry.registrants[i] = a
		}
	}
	return a
}

// sentAfter returns what the agent was sent from the mark on, each as the session and the text
func sentAfter(agent *echo, mark int) []string {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return slices.Clone(agent.sent[mark:])
}

// sentSoFar returns how many messages the agent was sent
func sentSoFar(agent *echo) int {
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return len(agent.sent)
}

// A chat the host did not know, whose session it read from the store just before a move of that session to another profile committed,
// reads its session again: it talks to a session of its own profile, and no route of the profile left leads into the moved session
func TestAChatThatReadItsSessionAsItMovedReadsItAgain(t *testing.T) {
	g, link, agent, store, race := movable(t)
	direct := Chat{ID: "u1", Kind: Direct}
	moved := talk(t, g, link, wrote(direct, "u1", "hello"))
	key := g.key(link, direct, Person{ID: "u1"})
	// The host knows the chat no more, as after a restart, so the next message reads its session from the store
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
		t.Fatal("the chat talks to the session that moved to another profile as it read it")
	}
	if session, err := store.Get(g.ctx, next); err != nil || session.GetProfile() != "default" {
		t.Fatalf("the chat goes on in %+v, %v", session, err)
	}
	for _, sent := range sentAfter(agent, mark) {
		if strings.HasPrefix(sent, moved+" ") {
			t.Fatalf("the moved session was sent %q", sent)
		}
	}
	entries, err := store.Routes(g.ctx, link.Platform.Name)
	if err != nil {
		t.Fatal(err)
	}
	kept := &route{}
	if err := json.Unmarshal([]byte(entries[key]), kept); err != nil || kept.Session != next {
		t.Fatalf("the chat's route is kept as %s, %v, want the session %s", entries[key], err, next)
	}
}

// The chats of an app read from the store just before a move of a session to another profile committed are read again, so the host keeps
// no chat of the profile left that leads into the moved session, and keeps every other chat
func TestChatsReadAsTheirSessionMovedAreReadAgain(t *testing.T) {
	g, link, _, store, race := movable(t)
	direct := Chat{ID: "u1", Kind: Direct}
	moved := talk(t, g, link, wrote(direct, "u1", "hello"))
	stayed := talk(t, g, link, wrote(Chat{ID: "u2", Kind: Direct}, "u2", "hello"))
	// The host knows no chat, as when its connection starts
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
		t.Fatalf("the host read the chats of the sessions %v and keeps the moved one %t, want only %s", read, still, stayed)
	}
}

// Work under way that still holds a chat the host forgot as its session moved to another profile, such as a message read meanwhile, never
// follows the moved session for that chat again, while a chat that was not forgotten follows its session
func TestAForgottenChatFollowsItsMovedSessionNoMore(t *testing.T) {
	g, link, agent, _, _ := routed(t)
	tracker := tracking(g, agent)
	direct := Chat{ID: "u1", Kind: Direct}
	session := talk(t, g, link, wrote(direct, "u1", "hello"))
	r := kept(t, g, link, wrote(direct, "u1", "hello"))
	if got := tracker.follows(); !slices.Equal(got, []string{session}) {
		t.Fatalf("a chat sending a message followed %v", got)
	}
	g.Moved("default", "other", []string{session})
	g.group.Wait()
	g.followed(link, r, true)
	g.followed(link, r, false)
	if got := tracker.follows(); !slices.Equal(got, []string{session}) {
		t.Fatalf("the forgotten chat followed the moved session again: %v", got)
	}
	g.mu.Lock()
	_, following := g.follows[session]
	g.mu.Unlock()
	if following || g.Attend("default", session) {
		t.Fatal("the host still follows the moved session for the chat it forgot")
	}
}

// A message whose session moved to another profile while the host readied that session for it goes to the session its chat finds in its
// own profile, and the moved session is sent nothing
func TestAMessageWhoseSessionMovedMeanwhileGoesToTheChatsOwnProfile(t *testing.T) {
	g, link, agent, store, _ := movable(t)
	tracker := tracking(g, agent)
	direct := Chat{ID: "u1", Kind: Direct}
	moved := talk(t, g, link, wrote(direct, "u1", "hello"))
	// The session moves as the host follows it for the next message, after that message found the chat and before it reaches the agent
	tracker.next(func() {
		if err := store.Move(g.ctx, moved, "other"); err != nil {
			t.Error(err)
		}
	})
	mark := sentSoFar(agent)
	next := talk(t, g, link, wrote(direct, "u1", "again"))
	g.group.Wait()
	if next == moved {
		t.Fatal("the message went to the session that moved to another profile")
	}
	if session, err := store.Get(g.ctx, next); err != nil || session.GetProfile() != "default" {
		t.Fatalf("the chat goes on in %+v, %v", session, err)
	}
	sent := sentAfter(agent, mark)
	if len(sent) != 1 || !strings.HasPrefix(sent[0], next+" ") {
		t.Fatalf("after the move the agent was sent %q, want one message to %s", sent, next)
	}
	if got := tracker.follows(); !slices.Equal(got, []string{moved, moved, next}) {
		t.Fatalf("the chat followed %v", got)
	}
}
