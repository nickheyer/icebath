package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/nickheyer/icebath/v2/internal/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// halting stubs a read-only sessions.Store that rejects writes as halted while serving Get and recording Note calls.
type halting struct {
	sessions.Store
	mu     sync.Mutex
	live   map[string]bool
	read   error
	looked func()
	notes  map[string][]string
}

func (h *halting) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": h} }

func (h *halting) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	h.mu.Lock()
	live, failed, looked := h.live[id], h.read, h.looked
	h.looked = nil
	h.mu.Unlock()
	if looked != nil {
		looked()
	}
	switch {
	case failed != nil:
		return nil, failed
	case !live:
		return nil, sessions.ErrNotFound
	}
	return &sessionsv1.Session{Id: id, Profile: "default"}, nil
}

func (h *halting) Note(_ context.Context, id string, _ int64, text string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.notes[id] = append(h.notes[id], text)
	return nil
}

// remove simulates session deletion and cleans up associated files.
func (h *halting) remove(host *sessions.Sessions, cfg *config.Config, id string) {
	h.mu.Lock()
	delete(h.live, id)
	h.mu.Unlock()
	host.Deleted(context.Background(), cfg, []string{id}, "delete", id)
}

// haltingAgent returns a test agent, run, registry, halting store, and config.
func haltingAgent(t *testing.T) (*Agent, *run, *sessions.Sessions, *halting, *config.Config) {
	t.Helper()
	cfg := config.New(t.TempDir())
	t.Cleanup(func() { cfg.Close() })
	host := sessions.New(cfg, nil)
	store := &halting{live: map[string]bool{"s1": true}, notes: map[string][]string{}}
	host.Register(store)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	a := &Agent{ctx: t.Context(), config: cfg, sessions: &host.Registry}
	t.Cleanup(a.working.Wait)
	return a, runFor("s1"), host, store, cfg
}

// runFor returns a run for id on the default profile.
func runFor(id string) *run {
	r := &run{profile: "default"}
	if id != "" {
		r.session.Store(&id)
	}
	return r
}

// replaced returns a halted store error.
func replaced() error {
	return sessions.Halted(errors.New("The session database file was replaced, so it takes no more writes."))
}

// asideFile returns the set-aside file path for id.
func asideFile(cfg *config.Config, id string) string {
	return filepath.Join(cfg.Dir(), "set-aside", id+".jsonl")
}

// asideLines reads all message texts from the set-aside file at path.
func asideLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for line := range strings.Lines(string(data)) {
		message := &sessionsv1.Message{}
		if err := protojson.Unmarshal([]byte(strings.TrimSpace(line)), message); err != nil {
			t.Fatal(err)
		}
		texts = append(texts, message.GetText())
	}
	return texts
}

// asideNotices returns whether r was marked diverted and a copy of its notices.
func asideNotices(r *run) (bool, []notice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.life.diverted, slices.Clone(r.notices)
}

// TestDivertKeepsLiveSession verifies that refused writes for a live session are diverted to the shared set-aside file and notified once.
func TestDivertKeepsLiveSession(t *testing.T) {
	a, r, _, store, cfg := haltingAgent(t)
	looked := false
	store.looked = func() { looked = true }
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if !looked {
		t.Fatal("message was diverted without checking if the session still exists")
	}
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	path := asideFile(cfg, "s1")
	if got := asideLines(t, path); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("set-aside file %s = %v, want [first second]", path, got)
	}
	diverted, notices := asideNotices(r)
	if !diverted || len(notices) != 1 || !strings.Contains(notices[0].text, path) {
		t.Fatalf("notices = %v, want one notice mentioning %s", notices, path)
	}
	a.working.Wait()
	store.mu.Lock()
	notes := slices.Clone(store.notes["s1"])
	store.mu.Unlock()
	if !slices.Equal(notes, []string{notices[0].text}) {
		t.Fatalf("stored notes = %v, want [%q]", notes, notices[0].text)
	}
}

// TestDivertRefusesDeletedSession verifies that diverting a message for a deleted session returns an error without creating a file or notice.
func TestDivertRefusesDeletedSession(t *testing.T) {
	a, r, host, store, cfg := haltingAgent(t)
	store.remove(host, cfg.In("default"), "s1")
	err := a.divert(r, replaced(), &sessionsv1.Message{Text: "lost"})
	if !errors.Is(err, sessions.ErrHalted) || !strings.Contains(err.Error(), "The session was deleted, so its messages were not preserved.") {
		t.Fatalf("divert(deleted) = %v, want ErrHalted and deleted message", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.Dir(), "set-aside")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected set-aside directory created for deleted session: %v", err)
	}
	if diverted, notices := asideNotices(r); diverted || len(notices) != 0 {
		t.Fatalf("unexpected diverted=%v notices=%v for deleted session", diverted, notices)
	}
}

// TestDeleteWaitsForDivert verifies that concurrent deletion waits for an active divert write and removes the set-aside file.
func TestDeleteWaitsForDivert(t *testing.T) {
	a, r, host, store, cfg := haltingAgent(t)
	deleted := make(chan struct{})
	parked := false
	// Start deletion right after Get confirms the session exists and wait until Deleted blocks on the registry lock.
	store.looked = func() {
		go func() {
			defer close(deleted)
			store.remove(host, cfg.In("default"), "s1")
		}()
		for {
			if waitsOnLock("sync.RWMutex.Lock", "(*Registry).Deleted") {
				parked = true
				return
			}
			select {
			case <-deleted:
				return
			default:
			}
			runtime.Gosched()
		}
	}
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "kept"}); err != nil {
		t.Fatal(err)
	}
	if !parked {
		t.Fatal("delete removed session files while divert was in progress")
	}
	<-deleted
	if _, err := os.Lstat(asideFile(cfg, "s1")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("set-aside file survived delete: %v", err)
	}
}

// TestDivertKeepsMessageWhenTheStoreCantBeRead verifies that divert writes the set-aside file when Get fails or no store is configured.
func TestDivertKeepsMessageWhenTheStoreCantBeRead(t *testing.T) {
	a, r, _, store, cfg := haltingAgent(t)
	store.read = errors.New("The session database could not be read.")
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "unread"}); err != nil {
		t.Fatal(err)
	}
	if got := asideLines(t, asideFile(cfg, "s1")); !slices.Equal(got, []string{"unread"}) {
		t.Fatalf("set-aside file after failed read = %v, want [unread]", got)
	}
	bare := config.New(t.TempDir())
	t.Cleanup(func() { bare.Close() })
	host := sessions.New(bare, nil)
	if err := bare.Use("default"); err != nil {
		t.Fatal(err)
	}
	b := &Agent{ctx: t.Context(), config: bare, sessions: &host.Registry}
	t.Cleanup(b.working.Wait)
	if _, err := b.store(); err == nil {
		t.Fatal("expected error when no store is registered")
	}
	if err := b.divert(runFor("s2"), replaced(), &sessionsv1.Message{Text: "storeless"}); err != nil {
		t.Fatal(err)
	}
	if got := asideLines(t, asideFile(bare, "s2")); !slices.Equal(got, []string{"storeless"}) {
		t.Fatalf("set-aside file without store = %v, want [storeless]", got)
	}
}

// TestDivertWithoutSession verifies that divert returns the store error directly when the run has no session ID.
func TestDivertWithoutSession(t *testing.T) {
	a, _, _, _, cfg := haltingAgent(t)
	r := runFor("")
	refused := replaced()
	if err := a.divert(r, refused, &sessionsv1.Message{Text: "nowhere"}); err != refused {
		t.Fatalf("divert without session = %v, want %v", err, refused)
	}
	if _, err := os.Lstat(filepath.Join(cfg.Dir(), "set-aside")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected set-aside directory created without session: %v", err)
	}
	if diverted, notices := asideNotices(r); diverted || len(notices) != 0 {
		t.Fatalf("unexpected notices=%v without session", notices)
	}
}

// TestStoredPick verifies that storedPick honors chosen routes and model locks unless overridden by session settings.
func TestStoredPick(t *testing.T) {
	settings := func(values map[string]any) string {
		t.Helper()
		raw, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	chosen := map[string]any{"provider": "vendor-a", "model": "model-b"}
	model, route, ok := storedPick(&sessionsv1.Session{Model: "model-a", Provider: "vendor-c",
		ModelConfig: settings(map[string]any{sessions.ChosenRouteKey: chosen})})
	if !ok || model != "model-b" || route.Provider == nil || *route.Provider != "vendor-a" {
		t.Errorf("chosen route pick = (%q, %v, %v)", model, route.Provider, ok)
	}
	model, route, ok = storedPick(&sessionsv1.Session{Model: "model-a", Provider: "vendor-c",
		ModelConfig: settings(map[string]any{sessions.ModelLockKey: map[string]any{"confirmed": true, "model": "model-a"}})})
	if !ok || model != "model-a" || route.Provider == nil || *route.Provider != "vendor-c" {
		t.Errorf("model lock pick = (%q, %v, %v)", model, route.Provider, ok)
	}
	for name, cell := range map[string]string{
		"its own model": settings(map[string]any{sessions.ChosenRouteKey: chosen,
			sessions.OverridesKey: map[string]any{"values": map[string]any{agentconfig.Model: "model-d"}}}),
		"no stored pick": settings(map[string]any{"model": "model-b"}),
		"no JSON":        "{",
	} {
		if model, _, ok := storedPick(&sessionsv1.Session{Model: "model-a", ModelConfig: cell}); ok {
			t.Errorf("storedPick(%s) unexpectedly returned (%q, ok=true)", name, model)
		}
	}
}
