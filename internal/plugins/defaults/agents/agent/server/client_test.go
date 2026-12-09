package server

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/tools"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// clientStore is a store of one session: Get answers it, and Update records the model settings each change wrote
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

// sent sets the message count the session answers with
func (c *clientStore) sent(messages int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.session.Messages = messages
}

// clientRun returns an agent over the store with the run of its session in place, the run holding the client the session stored. The
// run reads its history, so its notices are kept on the run and not written to the store
func clientRun(t *testing.T, store *clientStore) (*Agent, *run) {
	t.Helper()
	a := goalAgent(t, store)
	r := runFor(store.session.GetId())
	r.client, r.reading = storedClient(store.session), true
	a.runs = map[string]*run{store.session.GetId(): r}
	return a, r
}

// clientNotes returns the texts of the notices the run holds
func clientNotes(r *run) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var texts []string
	for _, n := range r.notices {
		texts = append(texts, n.text)
	}
	return texts
}

// A session made with the environment of a remote client is told the remote note with its first message and not with its second, and
// a client_env sent later replaces nothing of the client the create froze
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
		t.Fatalf("the first message told the session %q, want the remote note", got)
	}
	store.sent(1)
	if err := a.freeze(t.Context(), "s1", map[string]string{"PATH": "/other/bin"}, "host-a"); err != nil {
		t.Fatal(err)
	}
	if got := clientNotes(r); !slices.Equal(got, []string{remoteClientNote}) {
		t.Fatalf("the second message told the session %q, want the remote note once", got)
	}
	kept := r.shell()
	if kept == nil || kept.Local || !maps.Equal(kept.Env, remote.Env) || len(store.updates) != 0 {
		t.Fatalf("the session holds the client %+v after %d writes, want the client the create froze and no write", kept, len(store.updates))
	}
}

// A session without a client freezes the shell of its first message in one write and tells it once, and a client_env sent with a later
// message of the same session replaces nothing
func TestFreezeKeepsTheFirstClient(t *testing.T) {
	store := &clientStore{session: &sessionsv1.Session{Id: "s2", Profile: "default"}}
	a, r := clientRun(t, store)
	if err := a.freeze(t.Context(), "s2", map[string]string{"PATH": "/first/bin"}, ""); err != nil {
		t.Fatal(err)
	}
	first := r.shell()
	if first == nil || !first.Local || first.Env["PATH"] != "/first/bin" || len(store.updates) != 1 {
		t.Fatalf("the first message froze %+v in %d writes, want the local client with its PATH in one write", first, len(store.updates))
	}
	if client, ok := store.updates[0][sessions.ClientKey].(*tools.Client); !ok || client != first {
		t.Fatalf("the write stored %v, want the frozen client under %s", store.updates[0], sessions.ClientKey)
	}
	if err := a.freeze(t.Context(), "s2", map[string]string{"PATH": "/later/bin"}, ""); err != nil {
		t.Fatal(err)
	}
	if kept := r.shell(); kept != first || len(store.updates) != 1 || len(clientNotes(r)) != 0 {
		t.Fatalf("a later client_env left the client %+v after %d writes and the notes %q, want the first client alone", kept,
			len(store.updates), clientNotes(r))
	}
}
