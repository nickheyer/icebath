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

// halting is a store that refuses every write the way a halted store does and still answers reads: it has the sessions in live, fails
// each read with read when that is set, and keeps the notices stored for each session in notes. looked runs once, inside the next read,
// after the read found whether the store has the session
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

// remove deletes the session the way a delete does: the store no longer has it once the delete commits, and then the files that the
// session left beside the store go
func (h *halting) remove(host *sessions.Sessions, cfg *config.Config, id string) {
	h.mu.Lock()
	delete(h.live, id)
	h.mu.Unlock()
	host.Deleted(context.Background(), cfg, []string{id}, "delete", id)
}

// haltingAgent returns an agent over a store that has the session s1 and refuses every write, the host that removes the files of the
// sessions a delete removed, and the run for s1. The notices that a divert stores in the background are stored before the test ends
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

// runFor returns a run for the session id on the profile default, with no id for an empty one
func runFor(id string) *run {
	r := &run{profile: "default"}
	if id != "" {
		r.session.Store(&id)
	}
	return r
}

// replaced returns the refusal of a store that takes no more writes
func replaced() error {
	return sessions.Halted(errors.New("The session database file was replaced, so it takes no more writes."))
}

// asideFile returns the set-aside file for the session, in the folder that every profile shares
func asideFile(cfg *config.Config, id string) string {
	return filepath.Join(cfg.Dir(), "set-aside", id+".jsonl")
}

// asideLines returns the text of each message that the set-aside file at path keeps, in file order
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

// asideNotices returns whether the run marked its session as diverted and the notices it gave
func asideNotices(r *run) (bool, []notice) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.life.diverted, slices.Clone(r.notices)
}

// TestDivertKeepsLiveSession checks that a message the store refused for a session the store still has goes to the set-aside file for the
// session in the folder that every profile shares, after the store was asked whether it has the session, that a second message goes to
// the same file, and that the session is told about the file once
func TestDivertKeepsLiveSession(t *testing.T) {
	a, r, _, store, cfg := haltingAgent(t)
	looked := false
	store.looked = func() { looked = true }
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "first"}); err != nil {
		t.Fatal(err)
	}
	if !looked {
		t.Fatal("the message was set aside without asking the store whether it still has the session")
	}
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "second"}); err != nil {
		t.Fatal(err)
	}
	path := asideFile(cfg, "s1")
	if got := asideLines(t, path); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("the set-aside file %s keeps %v, want both messages", path, got)
	}
	diverted, notices := asideNotices(r)
	if !diverted || len(notices) != 1 || !strings.Contains(notices[0].text, path) {
		t.Fatalf("the session was told %v about its set-aside file, want one notice naming %s", notices, path)
	}
	a.working.Wait()
	store.mu.Lock()
	notes := slices.Clone(store.notes["s1"])
	store.mu.Unlock()
	if !slices.Equal(notes, []string{notices[0].text}) {
		t.Fatalf("the store keeps the notices %v, want the one notice", notes)
	}
}

// TestDivertRefusesDeletedSession checks that a message for a session that a delete removed after the store refused the write, and before
// the message was set aside, is refused with both reasons, and that it leaves no file and tells the session nothing
func TestDivertRefusesDeletedSession(t *testing.T) {
	a, r, host, store, cfg := haltingAgent(t)
	store.remove(host, cfg.In("default"), "s1")
	err := a.divert(r, replaced(), &sessionsv1.Message{Text: "lost"})
	if !errors.Is(err, sessions.ErrHalted) || !strings.Contains(err.Error(), "The session was deleted, so its messages were not set aside.") {
		t.Fatalf("setting aside a message for a deleted session gives %v, want the store's refusal and the deleted session", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.Dir(), "set-aside")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a message for a deleted session made the set-aside folder: %v", err)
	}
	if diverted, notices := asideNotices(r); diverted || len(notices) != 0 {
		t.Fatalf("the deleted session was told %v about a set-aside file", notices)
	}
}

// TestDeleteWaitsForDivert checks that a delete that commits while a message is being set aside, after the store was found to have the
// session, waits to remove the session's files until the message is written, and then removes the set-aside file with them, so no file
// outlives the session
func TestDeleteWaitsForDivert(t *testing.T) {
	a, r, host, store, cfg := haltingAgent(t)
	deleted := make(chan struct{})
	parked := false
	// The delete starts right after the read found the session. The read goes on once the delete waits on the lock to remove the files,
	// or once the delete is over when nothing holds it back, so the order is the same on every run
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
		t.Fatal("the delete removed the session's files while its message was being set aside")
	}
	<-deleted
	if _, err := os.Lstat(asideFile(cfg, "s1")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the set-aside file outlived the delete that waited for it: %v", err)
	}
}

// TestDivertKeepsMessageWhenTheStoreCantBeRead checks that a read of the session that fails, and settings that name no store, keep the
// message in the set-aside file, because only a store that answers that it has no such session refuses it
func TestDivertKeepsMessageWhenTheStoreCantBeRead(t *testing.T) {
	a, r, _, store, cfg := haltingAgent(t)
	store.read = errors.New("The session database could not be read.")
	if err := a.divert(r, replaced(), &sessionsv1.Message{Text: "unread"}); err != nil {
		t.Fatal(err)
	}
	if got := asideLines(t, asideFile(cfg, "s1")); !slices.Equal(got, []string{"unread"}) {
		t.Fatalf("the set-aside file keeps %v after a failed read, want the message", got)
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
		t.Fatal("settings with no store registered found a store")
	}
	if err := b.divert(runFor("s2"), replaced(), &sessionsv1.Message{Text: "storeless"}); err != nil {
		t.Fatal(err)
	}
	if got := asideLines(t, asideFile(bare, "s2")); !slices.Equal(got, []string{"storeless"}) {
		t.Fatalf("the set-aside file keeps %v with no store, want the message", got)
	}
}

// TestDivertWithoutSession checks that a run without a session gets the store's refusal back as it is, writes nothing and is told
// nothing, since there is no file to keep its message in
func TestDivertWithoutSession(t *testing.T) {
	a, _, _, _, cfg := haltingAgent(t)
	r := runFor("")
	refused := replaced()
	if err := a.divert(r, refused, &sessionsv1.Message{Text: "nowhere"}); err != refused {
		t.Fatalf("setting aside a message for a run without a session gives %v, want the store's refusal alone", err)
	}
	if _, err := os.Lstat(filepath.Join(cfg.Dir(), "set-aside")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("a message for a run without a session made the set-aside folder: %v", err)
	}
	if diverted, notices := asideNotices(r); diverted || len(notices) != 0 {
		t.Fatalf("a run without a session was told %v about a set-aside file", notices)
	}
}

// A resumed session runs the pick stored through the store verbs, a chosen route or a client's model lock, unless its own settings name a
// model, and a session whose settings hold neither, or are no JSON, runs as its record says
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
		t.Errorf("a chosen route resumes on %q, %v, %v", model, route.Provider, ok)
	}
	model, route, ok = storedPick(&sessionsv1.Session{Model: "model-a", Provider: "vendor-c",
		ModelConfig: settings(map[string]any{sessions.ModelLockKey: map[string]any{"confirmed": true, "model": "model-a"}})})
	if !ok || model != "model-a" || route.Provider == nil || *route.Provider != "vendor-c" {
		t.Errorf("a model lock resumes on %q, %v, %v", model, route.Provider, ok)
	}
	for name, cell := range map[string]string{
		"its own model": settings(map[string]any{sessions.ChosenRouteKey: chosen,
			sessions.OverridesKey: map[string]any{"values": map[string]any{agentconfig.Model: "model-d"}}}),
		"no stored pick": settings(map[string]any{"model": "model-b"}),
		"no JSON":        "{",
	} {
		if model, _, ok := storedPick(&sessionsv1.Session{Model: "model-a", ModelConfig: cell}); ok {
			t.Errorf("a session with %s resumes on the stored pick %q", name, model)
		}
	}
}
