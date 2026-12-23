package server

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// clientStore is a single-session stub store that records model_config updates.
type clientStore struct {
	sessions.Store
	mu      sync.Mutex
	session *sessionsv1.Session
	updates []map[string]any
}

func (c *clientStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": c}
}

func (c *clientStore) Get(_ context.Context, _ string) (*sessionsv1.Session, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return proto.Clone(c.session).(*sessionsv1.Session), nil
}

func (c *clientStore) Update(_ context.Context, _ string, change sessions.Change) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.updates = append(c.updates, change.ModelConfig)
	return nil
}

// sent updates the stub session's message count.
func (c *clientStore) sent(messages int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session.Messages = messages
}

// clientRun creates an Agent and run over store with r.reading=true so notices stay in memory instead of writing to the store.
func clientRun(t *testing.T, store *clientStore) (*Agent, *run) {
	t.Helper()
	a := goalAgent(t, store)
	r := runFor(store.session.GetId())
	r.client, r.reading = storedClient(store.session), true
	a.runs = map[string]*run{store.session.GetId(): r}
	return a, r
}

// clientNotes returns the notice texts recorded on r.
func clientNotes(r *run) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var texts []string
	for _, n := range r.notices {
		texts = append(texts, n.text)
	}
	return texts
}

// TestFreezeTellsTheClientTheCreateFrozeOnce verifies that a pre-frozen remote client emits remoteClientNote once and ignores subsequent client_env updates.
func TestFreezeTellsTheClientTheCreateFrozeOnce(t *testing.T) {
	remote, err := tools.FreezeClient(map[string]string{"PATH": "/remote/bin", "ICEBATH_INFERENCE_PROVIDER": "provider-a"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	settings, err := json.Marshal(map[string]any{sessions.ClientKey: remote})
	if err != nil {
		t.Fatal(err)
	}
	store := &clientStore{session: &sessionsv1.Session{Id: "s1", Profile: "default", ModelConfig: string(settings)}}
	a, r := clientRun(t, store)
	if err := a.freeze(t.Context(), "s1", map[string]string{"PATH": "/local/bin"}, "host-a"); err != nil {
		t.Fatal(err)
	}
	if got := clientNotes(r); !slices.Equal(got, []string{remoteClientNote}) {
		t.Fatalf("first message notices = %q, want remoteClientNote", got)
	}
	store.sent(1)
	if err := a.freeze(t.Context(), "s1", map[string]string{"PATH": "/other/bin"}, "host-a"); err != nil {
		t.Fatal(err)
	}
	if got := clientNotes(r); !slices.Equal(got, []string{remoteClientNote}) {
		t.Fatalf("second message notices = %q, want remoteClientNote once", got)
	}
	kept := r.shell()
	if kept == nil || kept.Local || !maps.Equal(kept.Env, remote.Env) || len(store.updates) != 0 {
		t.Fatalf("got client %+v after %d updates, want pre-frozen client with 0 updates", kept, len(store.updates))
	}
}

// TestFreezeKeepsTheFirstClient verifies that a session without a client freezes the first message's client and ignores later client_env updates.
func TestFreezeKeepsTheFirstClient(t *testing.T) {
	store := &clientStore{session: &sessionsv1.Session{Id: "s2", Profile: "default"}}
	a, r := clientRun(t, store)
	if err := a.freeze(t.Context(), "s2", map[string]string{"PATH": "/first/bin"}, ""); err != nil {
		t.Fatal(err)
	}
	first := r.shell()
	if first == nil || !first.Local || first.Env["PATH"] != "/first/bin" || len(store.updates) != 1 {
		t.Fatalf("first message froze %+v in %d updates, want local client with PATH in 1 update", first, len(store.updates))
	}
	if client, ok := store.updates[0][sessions.ClientKey].(*tools.Client); !ok || client != first {
		t.Fatalf("stored %v, want frozen client under %s", store.updates[0], sessions.ClientKey)
	}
	if err := a.freeze(t.Context(), "s2", map[string]string{"PATH": "/later/bin"}, ""); err != nil {
		t.Fatal(err)
	}
	if kept := r.shell(); kept != first || len(store.updates) != 1 || len(clientNotes(r)) != 0 {
		t.Fatalf("later client_env left client %+v after %d updates and notices %q, want initial client unchanged", kept,
			len(store.updates), clientNotes(r))
	}
}
