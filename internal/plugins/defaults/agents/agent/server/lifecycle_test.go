package server

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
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
	a := newTestAgent(t, cfg, &host.Registry)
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
	b := newTestAgent(t, bare, &host.Registry)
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

const (
	windowA = "aaaaaaaaaaaaaaaa"
	windowB = "bbbbbbbbbbbbbbbb"
)

// fakeWindows implements Windows with mutable liveness answers for X032 tests.
type fakeWindows struct {
	mu     sync.Mutex
	live   map[string]bool
	onGone []func(string)
}

func (w *fakeWindows) Live(id string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.live[id]
}

func (w *fakeWindows) OnGone(fn func(string)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onGone = append(w.onGone, fn)
}

func (w *fakeWindows) MoveViews(string, string, string) {}

func (w *fakeWindows) setLive(id string, on bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.live == nil {
		w.live = map[string]bool{}
	}
	w.live[id] = on
}

// endCountingStore wraps a SQLite Store to record Create and End calls.
type endCountingStore struct {
	sessions.Store
	creates atomic.Int32
	ends    atomic.Int32
}

func (s *endCountingStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

func (s *endCountingStore) Create(ctx context.Context, session *sessionsv1.Session, initial ...*sessionsv1.Message) (*sessionsv1.Session, error) {
	s.creates.Add(1)
	return s.Store.Create(ctx, session, initial...)
}

func (s *endCountingStore) End(ctx context.Context, id, reason string) error {
	s.ends.Add(1)
	return s.Store.End(ctx, id, reason)
}

// ctxRunner mounts a test-only Connect unary procedure on server.Server so tests can execute helpers
// with a real request context populated by the server's windowed interceptor chain.
type ctxRunner struct {
	mu sync.Mutex
	fn func(context.Context) error
}

const probeProcedure = "/test.Probe/Run"

func (c *ctxRunner) Mount(services *connect.Server) {
	services.Register(connect.Method{
		Spec: connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: probeProcedure},
		Handler: func(ctx context.Context, _ connect.Spec, stream connect.ServerStream) error {
			var req agentv1.StopRequest
			if err := stream.Receive(&req); err != nil {
				return err
			}
			c.mu.Lock()
			fn := c.fn
			c.mu.Unlock()
			if fn != nil {
				if err := fn(ctx); err != nil {
					return err
				}
			}
			return stream.Send(&agentv1.StopResponse{})
		},
	})
}

type windowRig struct {
	a       *Agent
	cfg     *config.Config
	store   *endCountingStore
	hooks   *hooks.Hooks
	wire    *scripted
	windows *fakeWindows
	srv     *server.Server
	ts      *httptest.Server
	probe   *ctxRunner
	id      string
}

func newWindowRig(t *testing.T) *windowRig {
	t.Helper()
	dir := t.TempDir()
	cfg := config.New(dir)
	host := sessions.New(cfg, nil)
	self, err := running.Join(dir, running.Process{Purpose: running.AsCommand})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { self.Close() })
	host.Running(self)
	sqliteconfig.Register(cfg)
	sqlitesessions.Register(&host.Registry, cfg)

	srv := server.New(cfg)
	probe := &ctxRunner{}
	srv.Register(probe)

	wire := &scripted{reply: "ok", arrived: make(chan string, 256)}
	providers := provider.New(cfg)
	providers.Register(ledgerSpecs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	wires.Register(wire)
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }, providers.Kept, nil)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	checks := new(approvals.Registry)
	approvals.New(cfg, helpers, nil).Register(checks)

	points := hooks.New(cfg)
	a := Register(&srv.Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &slash.New().Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), &points.Registry, new(projects.Registry), new(trajectories.Registry))

	fake := &fakeWindows{live: map[string]bool{}}
	a.mu.Lock()
	a.life.windows = fake
	a.mu.Unlock()

	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Connect(settings, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-default"}); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "a1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(modelsconfig.Overrides, map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
		modelsconfig.OverrideContext: 128000}}}); err != nil {
		t.Fatal(err)
	}

	plain, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	counted := &endCountingStore{Store: plain}
	host.Register(counted)

	session, err := counted.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "tui"})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	connecthttp.Mount(mux, srv.Services())
	ts := httptest.NewServer(mux)
	t.Cleanup(func() {
		ts.Close()
		a.Close()
		points.Close()
		host.Close()
		cfg.Close()
	})
	return &windowRig{
		a:       a,
		cfg:     cfg,
		store:   counted,
		hooks:   points,
		wire:    wire,
		windows: fake,
		srv:     srv,
		ts:      ts,
		probe:   probe,
		id:      session.GetId(),
	}
}

func (w *windowRig) run(t *testing.T) *run {
	t.Helper()
	r, err := w.a.run(w.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func windowHeaderInterceptor(windowID string) connect.ClientInterceptor {
	return func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if windowID != "" {
				if info, ok := connect.CallInfoForClientContext(ctx); ok {
					info.RequestHeader().Set(server.WindowHeader, windowID)
				}
			}
			return next(ctx, spec)
		}
	}
}

func (w *windowRig) remoteConn(windowID string) *connect.Client {
	return connect.NewClient(connecthttp.NewTransport(w.ts.Client(), w.ts.URL), windowHeaderInterceptor(windowID))
}

func (w *windowRig) remoteClient(windowID string) agentv1connect.AgentServiceClient {
	return agentv1connect.NewAgentServiceClient(w.remoteConn(windowID))
}

func (w *windowRig) inProcConn(windowID string) *connect.Client {
	return connect.NewClient(connectinprocess.New(w.srv.Services()), windowHeaderInterceptor(windowID))
}

func (w *windowRig) runInContext(t *testing.T, conn *connect.Client, fn func(context.Context) error) error {
	t.Helper()
	w.probe.mu.Lock()
	w.probe.fn = fn
	w.probe.mu.Unlock()
	var res agentv1.StopResponse
	return conn.CallUnary(t.Context(), connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: probeProcedure}, &agentv1.StopRequest{}, &res)
}

// TestALiveClaimKeepsOtherWindowsOut covers X032 #1: a live gone claim blocks other windows from Send, End, Leave, and Interrupt.
func TestALiveClaimKeepsOtherWindowsOut(t *testing.T) {
	w := newWindowRig(t)
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder, r.life.gone = "", windowA
	canWriteB := w.a.mayWrite(r, windowB, false)
	canWriteA := w.a.mayWrite(r, windowA, false)
	r.mu.Unlock()
	if canWriteB {
		t.Fatal("mayWrite(r, B, false) = true while A is live, want false")
	}
	if !canWriteA {
		t.Fatal("mayWrite(r, A, false) = false for claiming window A, want true")
	}

	bClient := w.remoteClient(windowB)
	ctx := t.Context()

	_, err := bClient.Send(ctx, &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: "blocked"})
	if connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "This session is open in another terminal. Clone it to continue here.") {
		t.Fatalf("Send from B err = %v, want FailedPrecondition 'open in another terminal'", err)
	}
	r.mu.Lock()
	holder, gone := r.holder, r.life.gone
	r.mu.Unlock()
	if holder != "" || gone != windowA {
		t.Fatalf("after refused Send from B: holder=%q gone=%q, want ('', %q)", holder, gone, windowA)
	}

	if _, err := bClient.End(ctx, &agentv1.EndRequest{Profile: "default", SessionId: w.id}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "open in another terminal") {
		t.Fatalf("End from B err = %v, want FailedPrecondition 'open in another terminal'", err)
	}
	if w.store.ends.Load() != 0 {
		t.Fatalf("store.End called %d times after refused End from B, want 0", w.store.ends.Load())
	}
	if _, err := bClient.Interrupt(ctx, &agentv1.InterruptRequest{Profile: "default", SessionId: w.id}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Interrupt from B err = %v, want FailedPrecondition", err)
	}
	leaveResp, err := bClient.Leave(ctx, &agentv1.LeaveRequest{Profile: "default", SessionId: w.id})
	if err != nil {
		t.Fatalf("Leave from B err = %v, want nil", err)
	}
	if leaveResp.GetEnded() || leaveResp.GetPending() {
		t.Fatalf("Leave from B = %+v, want empty response", leaveResp)
	}
	if stored, err := w.store.Get(ctx, w.id); err != nil || stored.GetEnded() != nil || w.store.ends.Load() != 0 {
		t.Fatalf("session ended after refused Leave from B: stored=%v err=%v ends=%d", stored.GetEnded(), err, w.store.ends.Load())
	}
}

// TestALapsedClaimPassesToTheNextWindow covers X032 #2: once the claiming window is no longer live,
// Send and attach hand ownership to the next window.
func TestALapsedClaimPassesToTheNextWindow(t *testing.T) {
	w := newWindowRig(t)
	r := w.run(t)
	w.windows.setLive(windowA, false)
	r.mu.Lock()
	r.holder, r.life.gone = "", windowA
	canWriteB := w.a.mayWrite(r, windowB, false)
	r.mu.Unlock()
	if !canWriteB {
		t.Fatal("mayWrite(r, B, false) = false after A lapsed, want true")
	}

	if _, err := w.remoteClient(windowB).Send(t.Context(), &agentv1.SendRequest{Profile: "default", SessionId: w.id, Text: "take over"}); err != nil {
		t.Fatalf("Send from B after A lapsed: %v", err)
	}
	w.wire.next(t)
	waitIdle(t, r)
	r.mu.Lock()
	holder, gone := r.holder, r.life.gone
	r.mu.Unlock()
	if holder != windowB || gone != "" {
		t.Fatalf("after Send from B: holder=%q gone=%q, want (%q, '')", holder, gone, windowB)
	}

	// Separately verify attach transfers ownership on a fresh state with a lapsed claim.
	w2 := newWindowRig(t)
	r2 := w2.run(t)
	w2.windows.setLive(windowA, false)
	r2.mu.Lock()
	r2.holder, r2.life.gone = "", windowA
	r2.mu.Unlock()
	if err := w2.a.attach(r2, windowB); err != nil {
		t.Fatalf("attach(r2, B): %v", err)
	}
	r2.mu.Lock()
	holder2, gone2 := r2.holder, r2.life.gone
	r2.mu.Unlock()
	if holder2 != windowB || gone2 != "" {
		t.Fatalf("after attach(B): holder=%q gone=%q, want (%q, '')", holder2, gone2, windowB)
	}
}

// TestAReleasedSessionKeepsItsClaimOnlyWhileTheWindowLives covers X032 #3:
// remains.holder keeps another window out while live and yields once the claiming window dies.
func TestAReleasedSessionKeepsItsClaimOnlyWhileTheWindowLives(t *testing.T) {
	ctx := t.Context()

	t.Run("live claiming window keeps B out", func(t *testing.T) {
		w := newWindowRig(t)
		w.windows.setLive(windowA, true)
		w.a.mu.Lock()
		w.a.life.remains[w.id] = runRemains{holder: windowA}
		w.a.mu.Unlock()

		if err := w.a.mayEndUnheld(ctx, w.id, windowB); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), heldElsewhere) {
			t.Fatalf("mayEndUnheld(B) = %v, want FailedPrecondition heldElsewhere", err)
		}
		if err := w.a.mayEndUnheld(ctx, w.id, windowA); err != nil {
			t.Fatalf("mayEndUnheld(A) = %v, want nil", err)
		}

		session, err := w.store.Get(ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		r, made := w.a.shown(session, windowB)
		if !made || r == nil {
			t.Fatalf("shown(B) = (%v, %v), want created run", r, made)
		}
		r.mu.Lock()
		holder, gone := r.holder, r.life.gone
		r.mu.Unlock()
		if holder != "" || gone != windowA {
			t.Fatalf("shown(B) with live A: holder=%q gone=%q, want ('', %q)", holder, gone, windowA)
		}

		// Fresh unheld session: Send from B that creates the run is refused.
		w2 := newWindowRig(t)
		w2.windows.setLive(windowA, true)
		w2.a.mu.Lock()
		w2.a.life.remains[w2.id] = runRemains{holder: windowA}
		w2.a.mu.Unlock()
		if _, err := w2.remoteClient(windowB).Send(ctx, &agentv1.SendRequest{Profile: "default", SessionId: w2.id, Text: "blocked"}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
			!strings.Contains(err.Error(), "open in another terminal") {
			t.Fatalf("Send from B on unheld claimed session = %v, want FailedPrecondition 'open in another terminal'", err)
		}
	})

	t.Run("lapsed claiming window hands session to B", func(t *testing.T) {
		w := newWindowRig(t)
		w.windows.setLive(windowA, false)
		w.a.mu.Lock()
		w.a.life.remains[w.id] = runRemains{holder: windowA}
		w.a.mu.Unlock()

		if err := w.a.mayEndUnheld(ctx, w.id, windowB); err != nil {
			t.Fatalf("mayEndUnheld(B) after A lapsed = %v, want nil", err)
		}
		session, err := w.store.Get(ctx, w.id)
		if err != nil {
			t.Fatal(err)
		}
		r, made := w.a.shown(session, windowB)
		if !made || r == nil {
			t.Fatalf("shown(B) after A lapsed = (%v, %v), want created run", r, made)
		}
		r.mu.Lock()
		holder, gone := r.holder, r.life.gone
		r.mu.Unlock()
		if holder != windowB || gone != "" {
			t.Fatalf("shown(B) after A lapsed: holder=%q gone=%q, want (%q, '')", holder, gone, windowB)
		}
	})
}

// TestARemoteWindowLeavesAnUnheldSession covers X032 #4: a remote window leaving an unheld unclaimed session ends it.
func TestARemoteWindowLeavesAnUnheldSession(t *testing.T) {
	w := newWindowRig(t)
	ctx := t.Context()

	resp, err := w.remoteClient(windowB).Leave(ctx, &agentv1.LeaveRequest{Profile: "default", SessionId: w.id})
	if err != nil {
		t.Fatalf("remote Leave err = %v", err)
	}
	if !resp.GetEnded() {
		t.Fatalf("remote Leave Ended = false, want true")
	}
	stored, err := w.store.Get(ctx, w.id)
	if err != nil || stored.GetEnded() == nil || stored.GetEndReason() != EndClientClose {
		t.Fatalf("session after remote Leave: ended=%v reason=%q err=%v, want ended with %q", stored.GetEnded(), stored.GetEndReason(), err, EndClientClose)
	}
}

// TestEndAndInterruptOfAnUnheldSessionRespectTheClaim covers X032 #5: End and Interrupt on an unheld session
// honor a live remains claim and proceed once that claim lapses.
func TestEndAndInterruptOfAnUnheldSessionRespectTheClaim(t *testing.T) {
	w := newWindowRig(t)
	ctx := t.Context()
	w.windows.setLive(windowA, true)
	w.a.mu.Lock()
	w.a.life.remains[w.id] = runRemains{holder: windowA}
	w.a.mu.Unlock()

	bClient := w.remoteClient(windowB)
	if _, err := bClient.End(ctx, &agentv1.EndRequest{Profile: "default", SessionId: w.id}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), heldElsewhere) {
		t.Fatalf("End from B with live claim = %v, want FailedPrecondition heldElsewhere", err)
	}
	if w.store.ends.Load() != 0 {
		t.Fatalf("store.End called %d times under live claim, want 0", w.store.ends.Load())
	}
	if _, err := bClient.Interrupt(ctx, &agentv1.InterruptRequest{Profile: "default", SessionId: w.id}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), heldElsewhere) {
		t.Fatalf("Interrupt from B with live claim = %v, want FailedPrecondition heldElsewhere", err)
	}

	w.windows.setLive(windowA, false)
	if _, err := bClient.Interrupt(ctx, &agentv1.InterruptRequest{Profile: "default", SessionId: w.id}); err != nil {
		t.Fatalf("Interrupt from B after claim lapsed = %v, want nil", err)
	}
	if _, err := bClient.End(ctx, &agentv1.EndRequest{Profile: "default", SessionId: w.id}); err != nil {
		t.Fatalf("End from B after claim lapsed = %v, want nil", err)
	}
	if w.store.ends.Load() != 1 {
		t.Fatalf("store.End calls after claim lapsed = %d, want 1", w.store.ends.Load())
	}
}

// TestTheServersOwnCallerIsNotAWindow covers X032 #6: an in-process caller with no window ID
// succeeds through gated on an unheld claimed session without taking holder or clearing gone.
func TestTheServersOwnCallerIsNotAWindow(t *testing.T) {
	w := newWindowRig(t)
	w.windows.setLive(windowA, true)
	w.a.mu.Lock()
	w.a.life.remains[w.id] = runRemains{holder: windowA}
	w.a.mu.Unlock()

	var r *run
	var gotErr error
	if err := w.runInContext(t, w.inProcConn(""), func(ctx context.Context) error {
		r, gotErr = w.a.gated(ctx, "default", w.id, true)
		return nil
	}); err != nil {
		t.Fatalf("probe RPC failed: %v", err)
	}
	if gotErr != nil || r == nil {
		t.Fatalf("gated(in-process, no window) = (%v, %v), want run and nil error", r, gotErr)
	}
	r.mu.Lock()
	holder, gone := r.holder, r.life.gone
	r.mu.Unlock()
	if holder != "" || gone != windowA {
		t.Fatalf("after in-process gated: holder=%q gone=%q, want ('', %q)", holder, gone, windowA)
	}
}

// TestWritableNamesTheOtherWindowForALiveClaim covers X032 #7: writable reports "open in another window"
// while a gone claim is live and "The server runs this session for tui" once gone is empty.
func TestWritableNamesTheOtherWindowForALiveClaim(t *testing.T) {
	w := newWindowRig(t)
	r := w.run(t)
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder, r.life.gone = "", windowA
	r.mu.Unlock()

	var gotErr error
	if err := w.runInContext(t, w.remoteConn(windowB), func(ctx context.Context) error {
		gotErr = w.a.writable(ctx, w.id)
		return nil
	}); err != nil {
		t.Fatalf("probe RPC failed: %v", err)
	}
	if connect.CodeOf(gotErr) != connect.CodeFailedPrecondition ||
		!strings.Contains(gotErr.Error(), "This session is open in another window. Clone it to change it here.") {
		t.Fatalf("writable(live gone=A) = %v, want 'open in another window'", gotErr)
	}

	r.mu.Lock()
	r.life.gone = ""
	r.mu.Unlock()

	gotErr = nil
	if err := w.runInContext(t, w.remoteConn(windowB), func(ctx context.Context) error {
		gotErr = w.a.writable(ctx, w.id)
		return nil
	}); err != nil {
		t.Fatalf("probe RPC failed: %v", err)
	}
	if connect.CodeOf(gotErr) != connect.CodeFailedPrecondition ||
		!strings.Contains(gotErr.Error(), "The server runs this session for tui. Clone it to change it here.") {
		t.Fatalf("writable(gone='') = %v, want 'The server runs this session for tui'", gotErr)
	}
}

// countingFinalizeHook records how many times on_session_finalize ran and returns a user-facing message.
type countingFinalizeHook struct {
	runs atomic.Int32
}

func (h *countingFinalizeHook) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{
		Point: hooks.SessionFinalize,
		Name:  "test-finalize-counter",
		Owner: "test",
		Run: func(context.Context, hooks.Event) (*hooks.Result, error) {
			h.runs.Add(1)
			return &hooks.Result{Message: "finalized once"}, nil
		},
	}}
}

// TestRenewIdempotencyAndEndedGuard verifies that a retried Renew with the same request_id returns the first successor without
// creating a second session or re-running finalize hooks, and a keyless retry on an already-renewed session is rejected.
func TestRenewIdempotencyAndEndedGuard(t *testing.T) {
	w := newWindowRig(t)
	ctx := t.Context()
	hook := &countingFinalizeHook{}
	w.hooks.Register(hook)

	client := w.remoteClient(windowA)
	first, err := client.Renew(ctx, &agentv1.RenewRequest{Profile: "default", SessionId: w.id, RequestId: "renew-key-1"})
	if err != nil {
		t.Fatalf("first Renew failed: %v", err)
	}
	if first.GetSessionId() == "" || first.GetSessionId() == w.id {
		t.Fatalf("first Renew returned session %q, want a new ID", first.GetSessionId())
	}
	if !slices.Equal(first.GetMessages(), []string{"finalized once"}) {
		t.Fatalf("first Renew messages = %v, want [finalized once]", first.GetMessages())
	}

	retry, err := client.Renew(ctx, &agentv1.RenewRequest{Profile: "default", SessionId: w.id, RequestId: "renew-key-1"})
	if err != nil {
		t.Fatalf("retried Renew failed: %v", err)
	}
	if retry.GetSessionId() != first.GetSessionId() {
		t.Fatalf("retried Renew session = %q, want %q", retry.GetSessionId(), first.GetSessionId())
	}
	if len(retry.GetMessages()) != 0 {
		t.Fatalf("retried Renew messages = %v, want empty", retry.GetMessages())
	}

	if _, err := client.Renew(ctx, &agentv1.RenewRequest{Profile: "default", SessionId: w.id}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("keyless retry Renew err = %v, want FailedPrecondition", err)
	}
	// Initial session plus one successor equals two total Create calls.
	if got := w.store.creates.Load(); got != 2 {
		t.Fatalf("store.Create calls = %d, want 2", got)
	}
	if got := hook.runs.Load(); got != 1 {
		t.Fatalf("on_session_finalize ran %d times, want 1", got)
	}
}

// TestShutAndShutIdleReleaseHolderClaim verifies explicit Shut and ShutIdle clear the holding window claim so other windows are not blocked.
func TestShutAndShutIdleReleaseHolderClaim(t *testing.T) {
	ctx := t.Context()
	for name, call := range map[string]func(*Agent, string) error{
		"Shut":     func(a *Agent, id string) error { return a.Shut(id) },
		"ShutIdle": func(a *Agent, id string) error { return a.ShutIdle(id) },
	} {
		t.Run(name, func(t *testing.T) {
			w := newWindowRig(t)
			r := w.run(t)
			w.windows.setLive(windowA, true)
			r.mu.Lock()
			r.holder = windowA
			r.mu.Unlock()

			if err := call(w.a, w.id); err != nil {
				t.Fatalf("%s(%s) = %v, want nil", name, w.id, err)
			}
			if err := w.a.mayEndUnheld(ctx, w.id, windowB); err != nil {
				t.Fatalf("mayEndUnheld(windowB) after %s = %v, want nil", name, err)
			}
		})
	}
}
