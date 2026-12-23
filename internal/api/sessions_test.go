package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// racing wraps a sessions.Store to hide existing declared generations on the first hidden reads, simulating concurrent request races.
type racing struct {
	sessions.Store
	// Number of initial DeclaredGenerations calls that return empty results.
	hidden int
	made   []string
}

func (r *racing) Bindings() authority.Bindings {
	return &racingBindings{Bindings: r.Store.Bindings(), store: r}
}

func (r *racing) Create(ctx context.Context, session *sessionsv1.Session, messages ...*sessionsv1.Message) (*sessionsv1.Session, error) {
	made, err := r.Store.Create(ctx, session, messages...)
	if err == nil {
		r.made = append(r.made, made.GetId())
	}
	return made, err
}

type racingBindings struct {
	authority.Bindings
	store *racing
}

func (b *racingBindings) DeclaredGenerations(ctx context.Context, base string) (map[int]string, error) {
	if b.store.hidden > 0 {
		b.store.hidden--
		return map[int]string{}, nil
	}
	return b.Bindings.DeclaredGenerations(ctx, base)
}

// retiring wraps a sessions.Store to return a stale epoch for the first left CurrentEpoch calls.
type retiring struct {
	sessions.Store
	stale authority.Epoch
	left  int
}

func (r *retiring) Epochs() authority.Epochs {
	return &retiringEpochs{Epochs: r.Store.Epochs(), store: r}
}

type retiringEpochs struct {
	authority.Epochs
	store *retiring
}

func (e *retiringEpochs) CurrentEpoch(ctx context.Context) (authority.Epoch, bool, error) {
	if e.store.left > 0 {
		e.store.left--
		return e.store.stale, true, nil
	}
	return e.Epochs.CurrentEpoch(ctx)
}

// storeOf returns the session store for cfg.
func storeOf(t *testing.T, a *API, cfg *config.Config) sessions.Store {
	t.Helper()
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// registered returns the session ID bound to generation n of key for cfg.Profile(), or empty if unbound.
func registered(t *testing.T, store sessions.Store, cfg *config.Config, key string, n int) string {
	t.Helper()
	held, found, err := store.Bindings().DeclaredSession(context.Background(), authority.GenerationRequest(declaredKey(cfg, key), n))
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		return ""
	}
	return held
}

// exists reports whether session is present in the store.
func exists(t *testing.T, store sessions.Store, session string) bool {
	t.Helper()
	_, err := store.Get(context.Background(), session)
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// retire marks session as retired directly in the store's SQLite database.
func retire(t *testing.T, store sessions.Store, session string) {
	t.Helper()
	path, _, _ := strings.Cut(store.Database(), "\x00")
	address, err := sqlitex.URI(path, "_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", address)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO retired_sessions (session_id, retired_at, expires) VALUES (?, ?, 0)`, session,
		float64(time.Now().UnixNano())/1e9); err != nil {
		t.Fatal(err)
	}
}

func TestDeclaredConversationsLiveInTheStore(t *testing.T) {
	a, cfg, _, _ := answering(t)
	store := storeOf(t, a, cfg)
	ctx := context.Background()
	// Declared conversation keys persist in the session store rather than state.json.
	first, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false)
	if err != nil || again != first || registered(t, store, cfg, "key:alpha", 0) != first {
		t.Fatalf("conversing returned %q (want %q, err=%v), generation 0=%q", again, first, err, registered(t, store, cfg, "key:alpha", 0))
	}
	if _, err := os.Stat(statePath(cfg)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("conversing unexpectedly created state.json: %v", err)
	}
	// Bound sessions store the DM route as session_key, caller as user_id, and generation key in the receipt.
	route := sessions.ChatKey(cfg.Profile(), Source, "dm", first)
	if session, err := store.Get(ctx, first); err != nil || session.GetPeer().GetSessionKey() != route || session.GetPeer().GetUserId() != "client-1" ||
		session.GetSource() != Source {
		t.Errorf("bound session = %v, %v", session, err)
	}
	if receipt, err := store.Bindings().APIBinding(ctx, first); err != nil || receipt == nil || receipt.Route != route ||
		receipt.Declared != authority.GenerationRequest(declaredKey(cfg, "key:alpha"), 0) || receipt.Source != authority.APISource ||
		receipt.Profile != cfg.Profile() {
		t.Errorf("binding receipt = %+v, %v", receipt, err)
	}
	// retold creates the next generation seeded with explicit history.
	told := []said{{sessionsv1.Role_ROLE_USER, "Where to?"}, {sessionsv1.Role_ROLE_ASSISTANT, "To Rome."}}
	second, err := a.retold(ctx, cfg, store, "key:alpha", "client-1", "Alpha", told)
	if err != nil || second == first || registered(t, store, cfg, "key:alpha", 1) != second {
		t.Fatalf("retold created %q (%v), generation 1=%q", second, err, registered(t, store, cfg, "key:alpha", 1))
	}
	if held, err := a.transcript(ctx, store, second); err != nil || !same(held, told) {
		t.Errorf("seeded transcript = %+v, %v", held, err)
	}
	if now, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false); err != nil || now != second {
		t.Errorf("conversing resolved to %q, want %q: %v", now, second, err)
	}
	// Deleting an earlier generation leaves it empty and preserves monotonic next-generation numbering.
	if _, err := store.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	if registered(t, store, cfg, "key:alpha", 0) != "" {
		t.Error("deleted session generation remained registered")
	}
	if now, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false); err != nil || now != second {
		t.Errorf("after delete conversing resolved to %q, want %q: %v", now, second, err)
	}
	third, err := a.retold(ctx, cfg, store, "key:alpha", "client-1", "Alpha", told)
	if err != nil || registered(t, store, cfg, "key:alpha", 2) != third || registered(t, store, cfg, "key:alpha", 0) != "" {
		t.Errorf("retold after delete created %q (%v), with gen 2=%q and gen 0=%q", third, err,
			registered(t, store, cfg, "key:alpha", 2), registered(t, store, cfg, "key:alpha", 0))
	}
	// Full-history matching reuses the matching generation or creates a new one if modified.
	one := []said{{sessionsv1.Role_ROLE_USER, "Hello"}, {sessionsv1.Role_ROLE_ASSISTANT, "Hi."}}
	other := []said{{sessionsv1.Role_ROLE_USER, "Hello"}, {sessionsv1.Role_ROLE_ASSISTANT, "Something else"}}
	w0, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", one, true)
	if err != nil {
		t.Fatal(err)
	}
	w1, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", other, true)
	if err != nil || w1 == w0 || registered(t, store, cfg, "chat:whole", 0) != w0 || registered(t, store, cfg, "chat:whole", 1) != w1 {
		t.Fatalf("edited whole history created %q after %q (%v)", w1, w0, err)
	}
	for what, wanted := range map[string]struct {
		history []said
		session string
	}{"first history": {one, w0}, "edited history": {other, w1}} {
		if found, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", wanted.history, true); err != nil || found != wanted.session {
			t.Errorf("%s matched %q, want %q: %v", what, found, wanted.session, err)
		}
	}
	if held, err := a.transcript(ctx, store, w1); err != nil || !same(held, other) {
		t.Errorf("edited session transcript = %+v, %v", held, err)
	}
	// Subsequent generations remain discoverable even after earlier generations are deleted.
	if _, err := store.Delete(ctx, w0); err != nil {
		t.Fatal(err)
	}
	if found, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", other, true); err != nil || found != w1 {
		t.Errorf("edited history matched %q after deleting gen 0, want %q: %v", found, w1, err)
	}
	w2, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", one, true)
	if err != nil || w2 == w0 || w2 == w1 || registered(t, store, cfg, "chat:whole", 2) != w2 {
		t.Errorf("re-created history created %q (%v), gen 2=%q", w2, err, registered(t, store, cfg, "chat:whole", 2))
	}
}

func TestDeclaredKeysOfTwoProfiles(t *testing.T) {
	a, cfg, _, _ := answering(t)
	if err := os.MkdirAll(cfg.ProfileDir("other"), 0o700); err != nil {
		t.Fatal(err)
	}
	theirs := cfg.In("other")
	store := storeOf(t, a, cfg)
	ctx := context.Background()
	mine, err := a.conversing(ctx, cfg, store, "conversation:trip", "client-1", "Trip", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	yours, err := a.conversing(ctx, theirs, store, "conversation:trip", "client-1", "Trip", nil, false)
	if err != nil || yours == mine {
		t.Fatalf("same key across profiles collided: mine=%q yours=%q (%v)", mine, yours, err)
	}
	if declaredKey(cfg, "conversation:trip") == declaredKey(theirs, "conversation:trip") {
		t.Error("expected distinct declared keys for different profiles")
	}
	if session, err := store.Get(ctx, yours); err != nil || session.GetProfile() != "other" {
		t.Errorf("second profile session = %v, %v", session, err)
	}
	for _, each := range []struct {
		cfg     *config.Config
		session string
	}{{cfg, mine}, {theirs, yours}} {
		if again, err := a.conversing(ctx, each.cfg, store, "conversation:trip", "client-1", "Trip", nil, false); err != nil || again != each.session ||
			registered(t, store, each.cfg, "conversation:trip", 0) != each.session {
			t.Errorf("profile %s resolved to %q, want %q: %v", each.cfg.Profile(), again, each.session, err)
		}
	}
	// Keys containing colon-number suffixes do not collide with generation numbers of another key.
	if plain, err := a.conversing(ctx, cfg, store, "conversation:trip:1", "client-1", "Trip", nil, false); err != nil || plain == mine ||
		registered(t, store, cfg, "conversation:trip", 1) != "" {
		t.Errorf("suffixed key collided: plain=%q mine=%q (%v)", plain, mine, err)
	}
}

func TestDeclaredConversationRefusals(t *testing.T) {
	a, cfg, _, _ := answering(t)
	store := storeOf(t, a, cfg)
	ctx := context.Background()
	open := func(who string, bound bool) string {
		t.Helper()
		session, err := a.open(ctx, cfg, store, who, "", nil, bound)
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	unbound := func(session, declared string) {
		t.Helper()
		if receipt, err := store.Bindings().APIBinding(ctx, session); err != nil || receipt != nil {
			t.Errorf("failed bind persisted receipt %+v, %v", receipt, err)
		}
		if held, found, err := store.Bindings().DeclaredSession(ctx, declared); err != nil || found {
			t.Errorf("failed bind registered %s -> %q, %v", declared, held, err)
		}
	}
	// Stale process epochs are retried transparently using the current epoch.
	stale, err := store.Epochs().BeginEpoch(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Epochs().BeginEpoch(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	session := open("client-1", true)
	once := &retiring{Store: store, stale: stale, left: 1}
	if err := a.bind(ctx, cfg, once, session, "declared-a", "client-1"); err != nil || once.left != 0 {
		t.Fatalf("bind after stale epoch retry returned %v (left=%d)", err, once.left)
	}
	if held, found, err := store.Bindings().DeclaredSession(ctx, "declared-a"); err != nil || !found || held != session {
		t.Errorf("retried bind registered %q, found=%v, %v", held, found, err)
	}
	// Exhausting stale-epoch retries returns ErrStaleEpoch without persisting bindings.
	session = open("client-1", true)
	err = a.bind(ctx, cfg, &retiring{Store: store, stale: stale, left: bindTries}, session, "declared-b", "client-1")
	if !errors.Is(err, fault.ErrStaleEpoch) || stored(err).Code != fault.ReasonStaleEpoch || stored(err).Status != http.StatusConflict {
		t.Errorf("exhausted stale epoch retries returned %v", err)
	}
	unbound(session, "declared-b")
	// Retired session IDs cannot be bound.
	session = open("client-1", true)
	retire(t, store, session)
	err = a.bind(ctx, cfg, store, session, "declared-c", "client-1")
	if refusal, refused := fault.Refused(err); !refused || refusal.Reason != fault.ReasonNotFound || stored(err).Status != http.StatusNotFound {
		t.Errorf("binding retired session ID returned %v", err)
	}
	unbound(session, "declared-c")
	// Conflicting declared keys are rejected with admission conflict.
	holder := open("client-1", true)
	if err := a.bind(ctx, cfg, store, holder, "declared-d", "client-1"); err != nil {
		t.Fatal(err)
	}
	session = open("client-1", true)
	err = a.bind(ctx, cfg, store, session, "declared-d", "client-1")
	if !taken(err) || stored(err).Code != fault.ReasonAdmissionConflict || stored(err).Status != http.StatusConflict {
		t.Errorf("conflicting declared key returned %v", err)
	}
	if receipt, err := store.Bindings().APIBinding(ctx, session); err != nil || receipt != nil {
		t.Errorf("conflicting bind persisted receipt %+v, %v", receipt, err)
	}
	// Sessions with an incompatible session_key cannot be bound to an API route.
	session = open("client-2", false)
	err = a.bind(ctx, cfg, store, session, "declared-e", "client-2")
	if refusal, refused := fault.Refused(err); !refused || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "session_key" || taken(err) {
		t.Errorf("mismatched session_key bind returned %v", err)
	}
	unbound(session, "declared-e")
	// Concurrent conversing generation conflicts clean up the loser's session and return the winner's session.
	winner, err := a.conversing(ctx, cfg, store, "key:race", "client-1", "Race", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	late := &racing{Store: store, hidden: 1}
	if found, err := a.conversing(ctx, cfg, late, "key:race", "client-1", "Race", nil, false); err != nil || found != winner || len(late.made) != 1 ||
		exists(t, store, late.made[0]) {
		t.Errorf("racing conversing returned %q (want %q, err=%v), created=%q", found, winner, err, late.made)
	}
	// Concurrent retold generation conflicts retry and claim the next generation number.
	told := []said{{sessionsv1.Role_ROLE_USER, "Again"}}
	late = &racing{Store: store, hidden: 1}
	moved, err := a.retold(ctx, cfg, late, "key:race", "client-1", "Race", told)
	if err != nil || len(late.made) != 1 || moved != late.made[0] || registered(t, store, cfg, "key:race", 1) != moved ||
		registered(t, store, cfg, "key:race", 0) != winner {
		t.Errorf("racing retold returned %q (%v), gen 1=%q", moved, err, registered(t, store, cfg, "key:race", 1))
	}
	// Exhausting generation retries returns the conflict and deletes all temporary sessions.
	lost := &racing{Store: store, hidden: bindTries}
	if _, err := a.conversing(ctx, cfg, lost, "key:race", "client-1", "Race", nil, false); !taken(err) || len(lost.made) != bindTries {
		t.Errorf("exhausted conversing race returned %v after creating %q", err, lost.made)
	}
	gone := lost.made
	lost = &racing{Store: store, hidden: bindTries}
	if _, err := a.retold(ctx, cfg, lost, "key:race", "client-1", "Race", told); !taken(err) || len(lost.made) != 1 {
		t.Errorf("exhausted retold race returned %v after creating %q", err, lost.made)
	}
	for _, made := range append(gone, lost.made...) {
		if exists(t, store, made) {
			t.Errorf("orphaned session %s was not deleted after failed bind", made)
		}
	}
	if registered(t, store, cfg, "key:race", 0) != winner || registered(t, store, cfg, "key:race", 2) != "" {
		t.Errorf("failed binds altered registered generations: gen 0=%q gen 2=%q", registered(t, store, cfg, "key:race", 0),
			registered(t, store, cfg, "key:race", 2))
	}
}
