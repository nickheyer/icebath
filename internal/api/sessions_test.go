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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// A store whose bindings show no generation of any declared conversation key to the first reads, the way a request sees them that read
// them before another request bound a generation, and that notes every session it creates
type racing struct {
	sessions.Store
	// How many reads of generations still find none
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

// A store whose epochs hand out an epoch another begin of this process retired, for as many reads as left says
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

// The API's session store of the test's profile
func storeOf(t *testing.T, a *API, cfg *config.Config) sessions.Store {
	t.Helper()
	store, err := a.runner.Store(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// The session the store registered the generation of the conversation key of the profile to, empty for none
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

// Whether the store still has the session
func exists(t *testing.T, store sessions.Store, session string) bool {
	t.Helper()
	_, err := store.Get(context.Background(), session)
	if err != nil && !errors.Is(err, sessions.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// Retires the session id the way a delete does, in the store's own database file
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
	// A conversation named by its key goes on where the key led, and the store, not the profile's state file, keeps where that is
	first, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	again, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false)
	if err != nil || again != first || registered(t, store, cfg, "key:alpha", 0) != first {
		t.Fatalf("the named conversation went on in %q after %q (%v), registered to %q", again, first, err, registered(t, store, cfg, "key:alpha", 0))
	}
	if _, err := os.Stat(statePath(cfg)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a conversation wrote the state file of the profile: %v", err)
	}
	// The bound session takes its route as its session key and the person the program talks for as its user, and its receipt names the
	// generation of the key
	route := sessions.ChatKey(cfg.Profile(), Source, "dm", first)
	if session, err := store.Get(ctx, first); err != nil || session.GetPeer().GetSessionKey() != route || session.GetPeer().GetUserId() != "client-1" ||
		session.GetSource() != Source {
		t.Errorf("the bound session is %v, %v", session, err)
	}
	if receipt, err := store.Bindings().APIBinding(ctx, first); err != nil || receipt == nil || receipt.Route != route ||
		receipt.Declared != authority.GenerationRequest(declaredKey(cfg, "key:alpha"), 0) || receipt.Source != authority.APISource ||
		receipt.Profile != cfg.Profile() {
		t.Errorf("the receipt of the bound session is %+v, %v", receipt, err)
	}
	// What a program tells was said starts the next generation of the key, which the key leads to from then on
	told := []said{{sessionsv1.Role_ROLE_USER, "Where to?"}, {sessionsv1.Role_ROLE_ASSISTANT, "To Rome."}}
	second, err := a.retold(ctx, cfg, store, "key:alpha", "client-1", "Alpha", told)
	if err != nil || second == first || registered(t, store, cfg, "key:alpha", 1) != second {
		t.Fatalf("the told history started %q (%v), registered as %q", second, err, registered(t, store, cfg, "key:alpha", 1))
	}
	if held, err := a.transcript(ctx, store, second); err != nil || !same(held, told) {
		t.Errorf("the session of the told history holds %+v, %v", held, err)
	}
	if now, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false); err != nil || now != second {
		t.Errorf("the key led to %q after the told history, not to %q: %v", now, second, err)
	}
	// A deleted session leaves its generation free, and the key leads to the last generation the store still holds, past the gap
	if _, err := store.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	if registered(t, store, cfg, "key:alpha", 0) != "" {
		t.Error("the generation of a deleted session is still registered")
	}
	if now, err := a.conversing(ctx, cfg, store, "key:alpha", "client-1", "Alpha", nil, false); err != nil || now != second {
		t.Errorf("after the delete the key led to %q, not to %q: %v", now, second, err)
	}
	third, err := a.retold(ctx, cfg, store, "key:alpha", "client-1", "Alpha", told)
	if err != nil || registered(t, store, cfg, "key:alpha", 2) != third || registered(t, store, cfg, "key:alpha", 0) != "" {
		t.Errorf("a history told after the delete started %q (%v) as generation 2 %q, generation 0 %q", third, err,
			registered(t, store, cfg, "key:alpha", 2), registered(t, store, cfg, "key:alpha", 0))
	}
	// A conversation told whole goes on in the generation whose session holds exactly what it tells, and starts the next one otherwise
	one := []said{{sessionsv1.Role_ROLE_USER, "Hello"}, {sessionsv1.Role_ROLE_ASSISTANT, "Hi."}}
	other := []said{{sessionsv1.Role_ROLE_USER, "Hello"}, {sessionsv1.Role_ROLE_ASSISTANT, "Something else"}}
	w0, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", one, true)
	if err != nil {
		t.Fatal(err)
	}
	w1, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", other, true)
	if err != nil || w1 == w0 || registered(t, store, cfg, "chat:whole", 0) != w0 || registered(t, store, cfg, "chat:whole", 1) != w1 {
		t.Fatalf("a changed history went on in %q after %q (%v)", w1, w0, err)
	}
	for what, wanted := range map[string]struct {
		history []said
		session string
	}{"the first history": {one, w0}, "the changed history": {other, w1}} {
		if found, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", wanted.history, true); err != nil || found != wanted.session {
			t.Errorf("%s sent again went on in %q, not in %q: %v", what, found, wanted.session, err)
		}
	}
	if held, err := a.transcript(ctx, store, w1); err != nil || !same(held, other) {
		t.Errorf("the session of the changed history holds %+v, %v", held, err)
	}
	// A generation the store holds past the gap of a deleted one is still found
	if _, err := store.Delete(ctx, w0); err != nil {
		t.Fatal(err)
	}
	if found, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", other, true); err != nil || found != w1 {
		t.Errorf("the changed history went on in %q past the deleted generation, not in %q: %v", found, w1, err)
	}
	w2, err := a.conversing(ctx, cfg, store, "chat:whole", "", "Hello", one, true)
	if err != nil || w2 == w0 || w2 == w1 || registered(t, store, cfg, "chat:whole", 2) != w2 {
		t.Errorf("the history of the deleted session started %q (%v), registered as %q", w2, err, registered(t, store, cfg, "chat:whole", 2))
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
		t.Fatalf("the same key in another profile went on in %q after %q (%v)", yours, mine, err)
	}
	if declaredKey(cfg, "conversation:trip") == declaredKey(theirs, "conversation:trip") {
		t.Error("two profiles register a conversation under one key")
	}
	if session, err := store.Get(ctx, yours); err != nil || session.GetProfile() != "other" {
		t.Errorf("the conversation of the other profile is in %v, %v", session, err)
	}
	for _, each := range []struct {
		cfg     *config.Config
		session string
	}{{cfg, mine}, {theirs, yours}} {
		if again, err := a.conversing(ctx, each.cfg, store, "conversation:trip", "client-1", "Trip", nil, false); err != nil || again != each.session ||
			registered(t, store, each.cfg, "conversation:trip", 0) != each.session {
			t.Errorf("the conversation of %s went on in %q, not in %q: %v", each.cfg.Profile(), again, each.session, err)
		}
	}
	// A key whose text looks like a later generation of another key names a conversation of its own
	if plain, err := a.conversing(ctx, cfg, store, "conversation:trip:1", "client-1", "Trip", nil, false); err != nil || plain == mine ||
		registered(t, store, cfg, "conversation:trip", 1) != "" {
		t.Errorf("a key that reads as a generation went on in %q beside %q (%v)", plain, mine, err)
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
			t.Errorf("a refused bind stored the receipt %+v, %v", receipt, err)
		}
		if held, found, err := store.Bindings().DeclaredSession(ctx, declared); err != nil || found {
			t.Errorf("a refused bind registered %s to %q, %v", declared, held, err)
		}
	}
	// An epoch another begin of this process retired after the bind read it is read again, and the bind made under the live one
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
		t.Fatalf("a bind over a retired epoch gave %v with %d stale reads left", err, once.left)
	}
	if held, found, err := store.Bindings().DeclaredSession(ctx, "declared-a"); err != nil || !found || held != session {
		t.Errorf("the bind made again registered %q, %v, %v", held, found, err)
	}
	// One that keeps meeting retired epochs stops with the refusal
	session = open("client-1", true)
	err = a.bind(ctx, cfg, &retiring{Store: store, stale: stale, left: bindTries}, session, "declared-b", "client-1")
	if !errors.Is(err, fault.ErrStaleEpoch) || stored(err).Code != fault.ReasonStaleEpoch || stored(err).Status != http.StatusConflict {
		t.Errorf("binds over retired epochs only gave %v", err)
	}
	unbound(session, "declared-b")
	// A session id a delete retired is never bound again
	session = open("client-1", true)
	retire(t, store, session)
	err = a.bind(ctx, cfg, store, session, "declared-c", "client-1")
	if refusal, refused := fault.Refused(err); !refused || refusal.Reason != fault.ReasonNotFound || stored(err).Status != http.StatusNotFound {
		t.Errorf("a bind of a retired id gave %v", err)
	}
	unbound(session, "declared-c")
	// A key another session holds is refused
	holder := open("client-1", true)
	if err := a.bind(ctx, cfg, store, holder, "declared-d", "client-1"); err != nil {
		t.Fatal(err)
	}
	session = open("client-1", true)
	err = a.bind(ctx, cfg, store, session, "declared-d", "client-1")
	if !taken(err) || stored(err).Code != fault.ReasonAdmissionConflict || stored(err).Status != http.StatusConflict {
		t.Errorf("a bind under a held key gave %v", err)
	}
	if receipt, err := store.Bindings().APIBinding(ctx, session); err != nil || receipt != nil {
		t.Errorf("a bind under a held key stored the receipt %+v, %v", receipt, err)
	}
	// A row on another session key is refused, as no bind takes a key it was not given
	session = open("client-2", false)
	err = a.bind(ctx, cfg, store, session, "declared-e", "client-2")
	if refusal, refused := fault.Refused(err); !refused || refusal.Reason != fault.ReasonAdmissionConflict || refusal.Field != "session_key" || taken(err) {
		t.Errorf("a bind of a row on another key gave %v", err)
	}
	unbound(session, "declared-e")
	// A conversation whose generation another request bound first goes on where that request left it, and the session opened for it goes
	winner, err := a.conversing(ctx, cfg, store, "key:race", "client-1", "Race", nil, false)
	if err != nil {
		t.Fatal(err)
	}
	late := &racing{Store: store, hidden: 1}
	if found, err := a.conversing(ctx, cfg, late, "key:race", "client-1", "Race", nil, false); err != nil || found != winner || len(late.made) != 1 ||
		exists(t, store, late.made[0]) {
		t.Errorf("the late request went on in %q, not in %q (%v), and opened %q", found, winner, err, late.made)
	}
	// A told history whose generation another request bound first takes the generation after it
	told := []said{{sessionsv1.Role_ROLE_USER, "Again"}}
	late = &racing{Store: store, hidden: 1}
	moved, err := a.retold(ctx, cfg, late, "key:race", "client-1", "Race", told)
	if err != nil || len(late.made) != 1 || moved != late.made[0] || registered(t, store, cfg, "key:race", 1) != moved ||
		registered(t, store, cfg, "key:race", 0) != winner {
		t.Errorf("the late told history is %q (%v), generation 1 %q", moved, err, registered(t, store, cfg, "key:race", 1))
	}
	// A request that meets a taken generation on every try stops with the refusal, and keeps nothing it opened
	lost := &racing{Store: store, hidden: bindTries}
	if _, err := a.conversing(ctx, cfg, lost, "key:race", "client-1", "Race", nil, false); !taken(err) || len(lost.made) != bindTries {
		t.Errorf("a request that always lost gave %v after opening %q", err, lost.made)
	}
	gone := lost.made
	lost = &racing{Store: store, hidden: bindTries}
	if _, err := a.retold(ctx, cfg, lost, "key:race", "client-1", "Race", told); !taken(err) || len(lost.made) != 1 {
		t.Errorf("a told history that always lost gave %v after opening %q", err, lost.made)
	}
	for _, made := range append(gone, lost.made...) {
		if exists(t, store, made) {
			t.Errorf("the session %s opened for a refused bind is kept", made)
		}
	}
	if registered(t, store, cfg, "key:race", 0) != winner || registered(t, store, cfg, "key:race", 2) != "" {
		t.Errorf("the refused requests changed the generations of the key: %q, %q", registered(t, store, cfg, "key:race", 0),
			registered(t, store, cfg, "key:race", 2))
	}
}
