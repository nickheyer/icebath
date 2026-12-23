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
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	providertarget "github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	slashv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/slash/v1"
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
	self, err := running.Join(dir, running.Process{Purpose: running.AsEmbedded})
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
	servingSessions(srv, cfg, host, &toolset.Registry, &wires.Registry)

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
	// One write for every setting, and a session store that does not wait for the disk: a rig is built for almost every test of the
	// package, and each settings write and each store commit that waits for the disk costs it tens of milliseconds.
	if err := settings.SetAll(map[string]any{
		providerconfig.Key + ".acme." + providerconfig.DefaultModel: "a1",
		modelsconfig.Overrides: map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
			modelsconfig.OverrideContext: 128000}}},
		sqliteconfig.Synchronous: "OFF",
	}); err != nil {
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

// servingSessions registers SessionService on srv and hands it to host, as compose does, so the agent makes, branches and deletes
// sessions through it.
func servingSessions(srv *server.Server, cfg *config.Config, host *sessions.Sessions, toolset *tools.Registry,
	wires *transport.Registry) {
	host.Serving(sessionsserver.Register(srv, cfg, host, prompt.New(), toolset, wires, nil, nil).Service())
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
		!strings.Contains(err.Error(), "This session is open in another window. Clone it to continue here.") {
		t.Fatalf("Send from B err = %v, want FailedPrecondition 'open in another window'", err)
	}
	r.mu.Lock()
	holder, gone := r.holder, r.life.gone
	r.mu.Unlock()
	if holder != "" || gone != windowA {
		t.Fatalf("after refused Send from B: holder=%q gone=%q, want ('', %q)", holder, gone, windowA)
	}

	if _, err := bClient.End(ctx, &agentv1.EndRequest{Profile: "default", SessionId: w.id}); connect.CodeOf(err) != connect.CodeFailedPrecondition ||
		!strings.Contains(err.Error(), "open in another window") {
		t.Fatalf("End from B err = %v, want FailedPrecondition 'open in another window'", err)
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
			!strings.Contains(err.Error(), "open in another window") {
			t.Fatalf("Send from B on unheld claimed session = %v, want FailedPrecondition 'open in another window'", err)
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

// TestRenewIdempotencyAndEndedGuard verifies that a retried Renew with the same request_id returns the first answer, the successor and
// what the finalize hooks said, without creating a second session or running the hooks again, and that a retry with another request_id
// or none on an already-renewed session is rejected.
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
	if !slices.Equal(retry.GetMessages(), first.GetMessages()) {
		t.Fatalf("retried Renew messages = %v, want the first answer's %v", retry.GetMessages(), first.GetMessages())
	}

	other := &agentv1.RenewRequest{Profile: "default", SessionId: w.id, RequestId: "renew-key-2"}
	if _, err := client.Renew(ctx, other); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("Renew with another request_id err = %v, want FailedPrecondition", err)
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

// declareWindow sends a real Server.Declare under the Connect interceptor context for windowID.
func declareWindow(t *testing.T, w *windowRig, windowID string, decl server.Declaration) {
	t.Helper()
	if err := w.runInContext(t, w.remoteConn(windowID), func(ctx context.Context) error {
		_, err := w.srv.Declare(ctx, decl)
		return err
	}); err != nil {
		t.Fatalf("Declare(%s): %v", windowID, err)
	}
}

// useRealWindows wires w.srv.Windows onto w.a so capability negotiation tests exercise the live tracker.
func useRealWindows(w *windowRig) {
	w.a.mu.Lock()
	w.a.life.windows = w.srv.Windows
	w.a.mu.Unlock()
}

// TestPerKindCapabilitiesAndFailClosedPrompts verifies per-kind capability filtering, fail-closed approvals,
// fast-fail clarify/secret prompts, Greet filtering, mid-prompt Declare downgrade withdrawal, and multi-watcher safety.
func TestPerKindCapabilitiesAndFailClosedPrompts(t *testing.T) {
	ctx := t.Context()

	t.Run("offers canonical request constants", func(t *testing.T) {
		w := newWindowRig(t)
		got := (&service{agent: w.a}).Offers().Requests
		want := []string{server.RequestApproval, server.RequestClarify, server.RequestSecret}
		if !slices.Equal(got, want) {
			t.Fatalf("Offers().Requests = %v, want %v", got, want)
		}
	})

	t.Run("clarify-only window fails closed on approvals and secrets", func(t *testing.T) {
		w := newWindowRig(t)
		useRealWindows(w)
		r := w.run(t)
		declareWindow(t, w, windowA, server.Declaration{HandledRequests: []string{server.RequestClarify}})

		ch := make(chan *agentv1.WatchResponse, 16)
		if err := w.a.attach(r, windowA); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		r.watchers[ch] = nil
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.watchers, ch)
			r.mu.Unlock()
			w.a.detach(r, windowA)
		}()

		if w.a.viewed(r) {
			t.Fatal("viewed(r) = true for clarify-only window, want false")
		}
		if w.a.canAnswer(r, server.RequestApproval) {
			t.Fatal("canAnswer(approval) = true for clarify-only window, want false")
		}
		if !w.a.canAnswer(r, server.RequestClarify) {
			t.Fatal("canAnswer(clarify) = false for clarify-only window, want true")
		}
		if w.a.canAnswer(r, server.RequestClarify, server.RequestSecret) {
			t.Fatal("canAnswer(clarify, secret) = true for clarify-only window, want false")
		}

		// Approvals must fail closed immediately instead of auto-approving or timing out.
		done := make(chan bool, 1)
		go func() {
			ok, _ := w.a.approvals.Confirm(ctx, approvals.Context{
				Session: w.id,
				Config:  w.a.settings(r),
				Source:  "tui",
				Viewing: func() bool { return w.a.viewed(r) },
			}, "reset", "clear history")
			done <- ok
		}()
		select {
		case ok := <-done:
			if ok {
				t.Fatal("Confirm auto-approved for clarify-only window, want fail-closed false")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Confirm stalled instead of failing closed for clarify-only window")
		}

		// Secret clarify must fast-fail with tools.Undelivered.
		secretReply, err := w.a.clarify(ctx, r, []tools.Question{{ID: "tok", Text: "API token", Secret: true}})
		if err != nil {
			t.Fatalf("secret clarify err = %v, want nil", err)
		}
		if secretReply.Outcome != tools.Undelivered || secretReply.Notice == "" {
			t.Fatalf("secret clarify = %+v, want Outcome=%q with non-empty Notice", secretReply, tools.Undelivered)
		}

		// An external Ask with a secret question must fast-fail with Unanswerable.
		if _, err := w.a.Ask(ctx, w.id, "ext", []tools.Question{{ID: "tok", Text: "API token", Secret: true}}); err == nil {
			t.Fatal("Ask(secret) succeeded for clarify-only window, want Unanswerable")
		} else if _, ok := errors.AsType[Unanswerable](err); !ok {
			t.Fatalf("Ask(secret) err = %T (%v), want Unanswerable", err, err)
		}

		// Non-secret clarify succeeds when the window answers it.
		clarifyDone := make(chan tools.Reply, 1)
		go func() {
			reply, _ := w.a.clarify(ctx, r, []tools.Question{{ID: "q1", Text: "Proceed?"}})
			clarifyDone <- reply
		}()
		var setID string
		deadline := time.After(3 * time.Second)
		for setID == "" {
			select {
			case ev := <-ch:
				if qs := ev.GetQuestions(); qs != nil && qs.GetId() != "" {
					setID = qs.GetId()
				}
			case <-deadline:
				t.Fatal("timed out waiting for non-secret Questions event")
			}
		}
		if _, err := w.a.Answer(ctx, w.id, setID, "q1", []string{"yes"}); err != nil {
			t.Fatalf("Answer: %v", err)
		}
		select {
		case reply := <-clarifyDone:
			if reply.Outcome != tools.Submitted || !slices.Equal(reply.Answers["q1"], []string{"yes"}) {
				t.Fatalf("clarify reply = %+v, want Submitted [yes]", reply)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for clarify reply")
		}
	})

	t.Run("Greet filters OpenRequests by window capability", func(t *testing.T) {
		w := newWindowRig(t)
		useRealWindows(w)
		r := w.run(t)
		declareWindow(t, w, windowA, server.Declaration{HandledRequests: []string{server.RequestApproval}})
		declareWindow(t, w, windowB, server.Declaration{HandledRequests: []string{server.RequestClarify}})

		// Place both a pending approval (via a capable window) and a pending secret question batch.
		r.mu.Lock()
		r.questions = &agentv1.Questions{
			Id:        "qset-secret",
			Questions: []*agentv1.Question{{Id: "s1", Text: "Secret", Secret: true}},
		}
		r.mu.Unlock()
		confirmCtx, cancelConfirm := context.WithCancel(ctx)
		defer cancelConfirm()
		confirmDone := make(chan struct{})
		go func() {
			defer close(confirmDone)
			w.a.approvals.Confirm(confirmCtx, approvals.Context{
				Session: w.id,
				Config:  w.a.settings(r),
				Source:  "tui",
				Viewer:  true,
				Viewing: func() bool { return true },
			}, "reset", "clear")
		}()
		waitUntil := time.Now().Add(3 * time.Second)
		for len(w.a.approvals.Pending(w.id)) == 0 && time.Now().Before(waitUntil) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(w.a.approvals.Pending(w.id)) == 0 {
			t.Fatal("expected pending approval")
		}

		svc := &service{agent: w.a}
		// windowA handles approval only: gets approval, omits questions.
		partA, err := svc.Greet(ctx, server.Hello{Profile: "default", Window: windowA, HandledRequests: []string{server.RequestApproval},
			Watermarks: map[string]int64{w.id: 0}})
		if err != nil {
			t.Fatalf("Greet(windowA): %v", err)
		}
		reqsA := partA.(*agentv1.HelloPart).GetOpenRequests()
		if len(reqsA) != 1 || reqsA[0].GetKind() != "approval" {
			t.Fatalf("Greet(windowA) OpenRequests = %v, want only [approval]", reqsA)
		}

		// windowB handles clarify only (not approval, not secret): gets neither approval nor secret questions.
		partB, err := svc.Greet(ctx, server.Hello{Profile: "default", Window: windowB, HandledRequests: []string{server.RequestClarify},
			Watermarks: map[string]int64{w.id: 0}})
		if err != nil {
			t.Fatalf("Greet(windowB): %v", err)
		}
		if reqsB := partB.(*agentv1.HelloPart).GetOpenRequests(); len(reqsB) != 0 {
			t.Fatalf("Greet(windowB) with secret question = %v, want empty", reqsB)
		}

		// Replace with non-secret questions so windowB receives questions while omitting approval.
		r.mu.Lock()
		r.questions = &agentv1.Questions{
			Id:        "qset-plain",
			Questions: []*agentv1.Question{{Id: "p1", Text: "Continue?"}},
		}
		r.mu.Unlock()
		partB2, err := svc.Greet(ctx, server.Hello{Profile: "default", Window: windowB, HandledRequests: []string{server.RequestClarify},
			Watermarks: map[string]int64{w.id: 0}})
		if err != nil {
			t.Fatalf("Greet(windowB plain): %v", err)
		}
		reqsB2 := partB2.(*agentv1.HelloPart).GetOpenRequests()
		if len(reqsB2) != 1 || reqsB2[0].GetKind() != "questions" {
			t.Fatalf("Greet(windowB plain) OpenRequests = %v, want only [questions]", reqsB2)
		}
		cancelConfirm()
		<-confirmDone
	})

	t.Run("mid-prompt Declare downgrade withdraws pending questions and approvals", func(t *testing.T) {
		w := newWindowRig(t)
		useRealWindows(w)
		r := w.run(t)
		declareWindow(t, w, windowA, server.Declaration{HandledRequests: []string{server.RequestApproval, server.RequestClarify}})

		ch := make(chan *agentv1.WatchResponse, 16)
		if err := w.a.attach(r, windowA); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		r.watchers[ch] = nil
		r.mu.Unlock()
		defer func() {
			r.mu.Lock()
			delete(r.watchers, ch)
			r.mu.Unlock()
			w.a.detach(r, windowA)
		}()

		clarifyDone := make(chan tools.Reply, 1)
		go func() {
			reply, _ := w.a.clarify(ctx, r, []tools.Question{{ID: "q1", Text: "Still there?"}})
			clarifyDone <- reply
		}()
		deadline := time.After(3 * time.Second)
		for {
			select {
			case ev := <-ch:
				if qs := ev.GetQuestions(); qs != nil && qs.GetId() != "" {
					goto gotQuestion
				}
			case <-deadline:
				t.Fatal("timed out waiting for Questions event")
			}
		}
	gotQuestion:
		// Downgrade windowA to display-only so CapabilitiesChanged withdraws the pending question batch.
		declareWindow(t, w, windowA, server.Declaration{ServerRequests: proto.Bool(false)})
		select {
		case reply := <-clarifyDone:
			if reply.Outcome != tools.Undelivered {
				t.Fatalf("after Declare downgrade clarify Outcome = %q, want %q", reply.Outcome, tools.Undelivered)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pending clarify was not withdrawn after Declare downgrade")
		}

		// Re-enable approval capability, raise an approval, then downgrade and verify immediate withdrawal.
		declareWindow(t, w, windowA, server.Declaration{HandledRequests: []string{server.RequestApproval}})
		confirmDone := make(chan bool, 1)
		go func() {
			ok, _ := w.a.approvals.Confirm(ctx, approvals.Context{
				Session: w.id,
				Config:  w.a.settings(r),
				Source:  "tui",
				Viewer:  true,
				Viewing: func() bool { return w.a.viewed(r) },
			}, "reset", "clear")
			confirmDone <- ok
		}()
		waitUntil := time.Now().Add(3 * time.Second)
		for len(w.a.approvals.Pending(w.id)) == 0 && time.Now().Before(waitUntil) {
			time.Sleep(5 * time.Millisecond)
		}
		if len(w.a.approvals.Pending(w.id)) == 0 {
			t.Fatal("expected pending approval before downgrade")
		}
		declareWindow(t, w, windowA, server.Declaration{ServerRequests: proto.Bool(false)})
		select {
		case ok := <-confirmDone:
			if ok {
				t.Fatal("Confirm returned true after Declare downgrade, want fail-closed false")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("pending approval was not withdrawn after Declare downgrade")
		}
	})

	t.Run("non-window watcher and SteerMessage capability check", func(t *testing.T) {
		w := newWindowRig(t)
		useRealWindows(w)
		r := w.run(t)
		declareWindow(t, w, windowA, server.Declaration{ServerRequests: proto.Bool(false)})

		winCh := make(chan *agentv1.WatchResponse, 8)
		chatCh := make(chan *agentv1.WatchResponse, 8)
		if err := w.a.attach(r, windowA); err != nil {
			t.Fatal(err)
		}
		r.mu.Lock()
		r.watchers[winCh] = nil
		r.watchers[chatCh] = nil
		r.mu.Unlock()
		if !w.a.canAnswer(r, server.RequestApproval) || !w.a.canAnswer(r, server.RequestClarify, server.RequestSecret) {
			t.Fatal("canAnswer = false when a non-window watcher is attached, want true")
		}
		r.mu.Lock()
		delete(r.watchers, chatCh)
		r.mu.Unlock()

		// SteerMessage from windowA (without approval capability) queues with viewer=false.
		r.mu.Lock()
		r.pauseQueue = 1
		r.mu.Unlock()
		steerCtx := context.WithValue(ctx, sentByKey{}, sentBy{window: true})
		if _, err := w.a.SteerMessage(steerCtx, w.id, "steer without approval"); err != nil {
			t.Fatalf("SteerMessage: %v", err)
		}
		r.mu.Lock()
		gotViewer := len(r.queue) > 0 && r.queue[len(r.queue)-1].viewer
		r.queue = nil
		r.mu.Unlock()
		if gotViewer {
			t.Fatal("SteerMessage set viewer=true for display-only window, want false")
		}

		// After declaring approval capability, SteerMessage queues with viewer=true.
		declareWindow(t, w, windowA, server.Declaration{HandledRequests: []string{server.RequestApproval}})
		if _, err := w.a.SteerMessage(steerCtx, w.id, "steer with approval"); err != nil {
			t.Fatalf("SteerMessage with approval: %v", err)
		}
		r.mu.Lock()
		gotViewer = len(r.queue) > 0 && r.queue[len(r.queue)-1].viewer
		r.queue = nil
		r.pauseQueue = 0
		delete(r.watchers, winCh)
		r.mu.Unlock()
		if !gotViewer {
			t.Fatal("SteerMessage set viewer=false for approval-capable window, want true")
		}
		w.a.detach(r, windowA)
	})
}

// testSlashCommands registers test slash commands for sessionless, UiAction, BusyStop, and rewrite checks.
type testSlashCommands struct {
	commands []slash.Command
}

func (r testSlashCommands) Commands(*config.Config) []slash.Command { return r.commands }

// rewriteCommandHook rewrites /ping into /mutator via hooks.PreCommand.
type rewriteCommandHook struct{}

func (rewriteCommandHook) Hooks(*config.Config) []hooks.Hook {
	return []hooks.Hook{{
		Point: hooks.PreCommand,
		Name:  "test-rewrite-ping",
		Owner: "test",
		Run: func(_ context.Context, event hooks.Event) (*hooks.Result, error) {
			if cmd, ok := event.(hooks.Command); ok && cmd.Name == "ping" {
				return &hooks.Result{
					Action: hooks.Rewrite,
					Set:    map[string]string{"command": "mutator", "args": "rewritten"},
				}, nil
			}
			return nil, nil
		},
	}}
}

// TestSlashCommandSessionlessUiActionNotifyAndIdempotency verifies sessionless Command, UiAction propagation on
// CommandResponse and SendResponse (without broadcasting to WatchResponse), Notify, RequestId idempotency,
// BusyStop without holding r.mu, post-rewrite write-gate re-verification, and reclaimable surface parity.
func TestSlashCommandSessionlessUiActionNotifyAndIdempotency(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)

	var pingRuns atomic.Int32
	var stopRuns atomic.Int32
	var mutRuns atomic.Int32
	w.a.slash.Register(testSlashCommands{commands: []slash.Command{
		{
			Name:        "ping",
			Help:        "Ping test command",
			Sessionless: true,
			ReadOnly:    true,
			Run: func(_ context.Context, call *slash.Call) (string, error) {
				pingRuns.Add(1)
				call.Open(&slash.UiAction{
					Kind:     slash.UiActionOpenView,
					Target:   "settings",
					Argument: "general",
				})
				return call.Cwd + ":" + call.Argument, nil
			},
		},
		{
			Name:        "staticui",
			Help:        "Static UI action command",
			Sessionless: true,
			ReadOnly:    true,
			UiAction:    &slash.UiAction{Kind: slash.UiActionOpenView, Target: "models"},
			Run: func(context.Context, *slash.Call) (string, error) {
				return "Models.", nil
			},
		},
		{
			Name: "needsess",
			Help: "Session-bound test command",
			Run: func(_ context.Context, _ *slash.Call) (string, error) {
				return "ok", nil
			},
		},
		{
			Name: "stopper",
			Help: "BusyStop test command",
			Busy: slash.BusyStop,
			Run: func(_ context.Context, _ *slash.Call) (string, error) {
				stopRuns.Add(1)
				return "stopped-and-ran", nil
			},
		},
		{
			Name: "mutator",
			Help: "Mutating test command",
			Run: func(_ context.Context, call *slash.Call) (string, error) {
				mutRuns.Add(1)
				return "mutated:" + call.Argument, nil
			},
		},
	}})

	clientA := w.remoteClient(windowA)

	// Sessionless command with Folder, UiAction, and RequestId idempotency.
	resp, err := clientA.Command(ctx, &agentv1.CommandRequest{
		Profile:   "default",
		Line:      "/ping hello",
		Folder:    "/workspace/demo",
		Surface:   "web",
		RequestId: "cmd-id-1",
	})
	if err != nil {
		t.Fatalf("sessionless Command(/ping): %v", err)
	}
	if resp.GetOutcome() != commandRan || resp.GetOutput() != "/workspace/demo:hello" {
		t.Fatalf("sessionless Command(/ping) = %+v, want ran with /workspace/demo:hello", resp)
	}
	if action := resp.GetUiAction(); action == nil || action.GetKind() != slashv1.UiActionKind_UI_ACTION_KIND_OPEN_VIEW ||
		action.GetTarget() != "settings" || action.GetArgument() != "general" {
		t.Fatalf("sessionless Command(/ping) UiAction = %v, want open_view settings general", action)
	}
	retry, err := clientA.Command(ctx, &agentv1.CommandRequest{
		Profile:   "default",
		Line:      "/ping hello",
		Folder:    "/workspace/demo",
		Surface:   "web",
		RequestId: "cmd-id-1",
	})
	if err != nil {
		t.Fatalf("retried sessionless Command(/ping): %v", err)
	}
	if pingRuns.Load() != 1 || retry.GetOutput() != resp.GetOutput() || retry.GetUiAction().GetTarget() != "settings" {
		t.Fatalf("idempotent retry runs=%d resp=%+v", pingRuns.Load(), retry)
	}
	// Another request ID, and none, run the command again.
	for i, id := range []string{"cmd-id-2", ""} {
		if _, err := clientA.Command(ctx, &agentv1.CommandRequest{Profile: "default", Line: "/ping hello", Folder: "/workspace/demo",
			Surface: "web", RequestId: id}); err != nil {
			t.Fatalf("Command(/ping) with request ID %q: %v", id, err)
		}
		if want := int32(i + 2); pingRuns.Load() != want {
			t.Fatalf("Command(/ping) with request ID %q ran the command %d times in all, want %d", id, pingRuns.Load(), want)
		}
	}

	// A bare call whose Run asks for nothing itself asks the client for the command's listed UiAction.
	staticResp, err := clientA.Command(ctx, &agentv1.CommandRequest{Profile: "default", Line: "/staticui"})
	if err != nil {
		t.Fatalf("sessionless Command(/staticui): %v", err)
	}
	if staticResp.GetUiAction().GetTarget() != "models" {
		t.Fatalf("/staticui UiAction = %v, want target models", staticResp.GetUiAction())
	}

	// Non-sessionless command without a session returns InvalidArgument.
	if _, err := clientA.Command(ctx, &agentv1.CommandRequest{Profile: "default", Line: "/needsess"}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("sessionless Command(/needsess) err = %v, want InvalidArgument", err)
	}

	// Session-bound Notify=false suppresses notices, Notify=true posts notices, and Send propagates UiAction without broadcasting it.
	r := w.run(t)
	ch := make(chan *agentv1.WatchResponse, 32)
	r.mu.Lock()
	r.holder = windowA
	r.watchers[ch] = nil
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	}()
	drain := func() []*agentv1.WatchResponse {
		var got []*agentv1.WatchResponse
		for {
			select {
			case ev := <-ch:
				got = append(got, ev)
			default:
				return got
			}
		}
	}

	if _, err := clientA.Command(ctx, &agentv1.CommandRequest{
		Profile:   "default",
		SessionId: w.id,
		Line:      "/ping quiet",
		Notify:    false,
	}); err != nil {
		t.Fatalf("Command Notify=false: %v", err)
	}
	for _, ev := range drain() {
		if noticeText(ev) != "" {
			t.Fatalf("unexpected notice for Notify=false: %q", noticeText(ev))
		}
	}

	if _, err := clientA.Command(ctx, &agentv1.CommandRequest{
		Profile:   "default",
		SessionId: w.id,
		Line:      "/ping loud",
		Notify:    true,
	}); err != nil {
		t.Fatalf("Command Notify=true: %v", err)
	}
	sawLoud := false
	for _, ev := range drain() {
		if strings.Contains(noticeText(ev), "loud") {
			sawLoud = true
		}
	}
	if !sawLoud {
		t.Fatal("expected notice for Notify=true command")
	}

	sendResp, err := clientA.Send(ctx, &agentv1.SendRequest{
		Profile:   "default",
		SessionId: w.id,
		Text:      "/ping via-send",
		Surface:   "web",
	})
	if err != nil {
		t.Fatalf("Send(/ping): %v", err)
	}
	if sendResp.GetUiAction().GetTarget() != "settings" {
		t.Fatalf("Send(/ping) UiAction = %v, want target settings", sendResp.GetUiAction())
	}
	_ = drain()

	// BusyStop stops an active turn and waits for idle without holding r.mu.
	turnCtx, cancelTurn := context.WithCancel(ctx)
	turnEnded := make(chan struct{})
	r.mu.Lock()
	r.markBusy(true)
	r.stop = cancelTurn
	r.mu.Unlock()
	go func() {
		defer close(turnEnded)
		<-turnCtx.Done()
		r.mu.Lock()
		r.stop = nil
		r.markBusy(false)
		r.mu.Unlock()
	}()
	stopResp, err := clientA.Command(ctx, &agentv1.CommandRequest{
		Profile:   "default",
		SessionId: w.id,
		Line:      "/stopper",
	})
	if err != nil {
		t.Fatalf("Command(/stopper BusyStop): %v", err)
	}
	<-turnEnded
	if stopResp.GetOutput() != "stopped-and-ran" || stopRuns.Load() != 1 {
		t.Fatalf("BusyStop Command = %+v runs=%d", stopResp, stopRuns.Load())
	}

	// Post-rewrite write-gate re-verification: windowA holds r, hook rewrites read-only /ping into mutating /mutator,
	// so windowB must be rejected with FailedPrecondition.
	w.windows.setLive(windowA, true)
	r.mu.Lock()
	r.holder = windowA
	r.mu.Unlock()
	w.hooks.Register(rewriteCommandHook{})
	if _, err := w.remoteClient(windowB).Command(ctx, &agentv1.CommandRequest{
		Profile:   "default",
		SessionId: w.id,
		Line:      "/ping sneak",
	}); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("rewritten mutating command from windowB err = %v, want FailedPrecondition", err)
	}
	if mutRuns.Load() != 0 {
		t.Fatalf("mutator ran %d times for refused windowB, want 0", mutRuns.Load())
	}

	// Surface parity: web and webapp are reclaimable just like tui and cli.
	for _, surf := range []string{"tui", "web", "webapp", "cli", ""} {
		if !leftBehind(surf) {
			t.Errorf("leftBehind(%q) = false, want true", surf)
		}
	}
	if leftBehind("telegram") {
		t.Error("leftBehind(telegram) = true, want false")
	}
}

// TestAgentCrudRPCsAndGuards verifies Aliases, QuickCommands, and Personalities CRUD RPCs,
// write-RPC CanLower guards, and API key preservation without leaking secrets.
func TestAgentCrudRPCsAndGuards(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	client := w.remoteClient(windowA)

	// All 6 write RPCs must be guarded by server.CanLower.
	guards := (&service{agent: w.a}).Guards()
	for _, proc := range []string{
		agentv1connect.AgentServiceSaveAliasProcedure,
		agentv1connect.AgentServiceRemoveAliasProcedure,
		agentv1connect.AgentServiceSaveQuickCommandProcedure,
		agentv1connect.AgentServiceRemoveQuickCommandProcedure,
		agentv1connect.AgentServiceSavePersonalityProcedure,
		agentv1connect.AgentServiceRemovePersonalityProcedure,
	} {
		if guards[proc] != server.CanLower {
			t.Errorf("Guards()[%q] = %q, want %q", proc, guards[proc], server.CanLower)
		}
	}

	// Aliases: save with api_key, ensure responses redact api_key and set HasApiKey, and empty api_key preserves stored key.
	savedAlias, err := client.SaveAlias(ctx, &agentv1.SaveAliasRequest{
		Profile: "default",
		Alias: &agentv1.ModelAlias{
			Name:     "fast",
			Model:    "model-a",
			Provider: "acme",
			ApiKey:   "secret-token-1",
		},
	})
	if err != nil {
		t.Fatalf("SaveAlias: %v", err)
	}
	if savedAlias.GetAlias().GetApiKey() != "" || !savedAlias.GetAlias().GetHasApiKey() {
		t.Fatalf("SaveAlias returned %+v, want empty ApiKey and HasApiKey=true", savedAlias.GetAlias())
	}
	updatedAlias, err := client.SaveAlias(ctx, &agentv1.SaveAliasRequest{
		Profile: "default",
		Alias: &agentv1.ModelAlias{
			Name:     "fast",
			Model:    "model-b",
			Provider: "acme",
		},
	})
	if err != nil {
		t.Fatalf("SaveAlias update without ApiKey: %v", err)
	}
	if updatedAlias.GetAlias().GetApiKey() != "" || !updatedAlias.GetAlias().GetHasApiKey() || updatedAlias.GetAlias().GetModel() != "model-b" {
		t.Fatalf("SaveAlias update = %+v, want model-b with preserved HasApiKey=true and empty ApiKey", updatedAlias.GetAlias())
	}
	listedAliases, err := client.Aliases(ctx, &agentv1.AliasesRequest{Profile: "default"})
	if err != nil {
		t.Fatalf("Aliases: %v", err)
	}
	if len(listedAliases.GetAliases()) != 1 || listedAliases.GetAliases()[0].GetApiKey() != "" || !listedAliases.GetAliases()[0].GetHasApiKey() {
		t.Fatalf("Aliases = %+v, want 1 redacted alias with HasApiKey=true", listedAliases.GetAliases())
	}
	if stored, _ := w.cfg.In("default").Stored(agentconfig.Aliases + ".fast").(map[string]any); aliasField(stored[providertarget.ShortcutKey]) != "secret-token-1" {
		t.Fatalf("stored alias api_key = %q, want preserved secret-token-1", aliasField(stored[providertarget.ShortcutKey]))
	}
	removedAlias, err := client.RemoveAlias(ctx, &agentv1.RemoveAliasRequest{Profile: "default", Name: "fast"})
	if err != nil || !removedAlias.GetRemoved() {
		t.Fatalf("RemoveAlias = (%+v, %v), want Removed=true", removedAlias, err)
	}
	removedAgain, err := client.RemoveAlias(ctx, &agentv1.RemoveAliasRequest{Profile: "default", Name: "fast"})
	if err != nil || removedAgain.GetRemoved() {
		t.Fatalf("second RemoveAlias = (%+v, %v), want Removed=false", removedAgain, err)
	}

	// QuickCommands: save exec, reject self-cycle alias, list, and remove.
	savedQuick, err := client.SaveQuickCommand(ctx, &agentv1.SaveQuickCommandRequest{
		Profile: "default",
		Command: &agentv1.QuickCommand{Name: "/check", Type: agentconfig.QuickExec, Command: "echo ok", Description: "Run check"},
	})
	if err != nil {
		t.Fatalf("SaveQuickCommand: %v", err)
	}
	if savedQuick.GetCommand().GetName() != "check" || savedQuick.GetCommand().GetType() != agentconfig.QuickExec {
		t.Fatalf("SaveQuickCommand = %+v", savedQuick.GetCommand())
	}
	if _, err := client.SaveQuickCommand(ctx, &agentv1.SaveQuickCommandRequest{
		Profile: "default",
		Command: &agentv1.QuickCommand{Name: "loop", Type: agentconfig.QuickAlias, Command: "/loop"},
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("self-cycle SaveQuickCommand err = %v, want InvalidArgument", err)
	}
	listedQuicks, err := client.QuickCommands(ctx, &agentv1.QuickCommandsRequest{Profile: "default"})
	if err != nil || len(listedQuicks.GetCommands()) != 1 || listedQuicks.GetCommands()[0].GetName() != "check" {
		t.Fatalf("QuickCommands = (%+v, %v)", listedQuicks, err)
	}
	if resp, err := client.RemoveQuickCommand(ctx, &agentv1.RemoveQuickCommandRequest{Profile: "default", Name: "check"}); err != nil || !resp.GetRemoved() {
		t.Fatalf("RemoveQuickCommand = (%+v, %v), want Removed=true", resp, err)
	}

	// Personalities: reject reserved name, save custom, select as active, remove and verify active cleared.
	if _, err := client.SavePersonality(ctx, &agentv1.SavePersonalityRequest{
		Profile:     "default",
		Personality: &agentv1.Personality{Name: "default", SystemPrompt: "nope"},
	}); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("reserved SavePersonality err = %v, want InvalidArgument", err)
	}
	if _, err := client.SavePersonality(ctx, &agentv1.SavePersonalityRequest{
		Profile:     "default",
		Personality: &agentv1.Personality{Name: "calm", Description: "Steady tone", SystemPrompt: "Stay calm.", Tone: "measured"},
	}); err != nil {
		t.Fatalf("SavePersonality: %v", err)
	}
	if err := w.cfg.In("default").Set(agentconfig.Personality, "calm"); err != nil {
		t.Fatal(err)
	}
	listedPers, err := client.Personalities(ctx, &agentv1.PersonalitiesRequest{Profile: "default"})
	if err != nil || len(listedPers.GetPersonalities()) != 1 || listedPers.GetPersonalities()[0].GetName() != "calm" {
		t.Fatalf("Personalities = (%+v, %v)", listedPers, err)
	}
	if resp, err := client.RemovePersonality(ctx, &agentv1.RemovePersonalityRequest{Profile: "default", Name: "calm"}); err != nil || !resp.GetRemoved() {
		t.Fatalf("RemovePersonality = (%+v, %v), want Removed=true", resp, err)
	}
	if active := w.cfg.In("default").GetString(agentconfig.Personality); active != "" {
		t.Fatalf("active personality after removal = %q, want empty", active)
	}
}

// TestDelegateDisplayAndExtensionEventFields verifies delegation display metadata and short event name + timestamp on ExtensionEvent.
func TestDelegateDisplayAndExtensionEventFields(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)

	defs := delegates{w.a}.Tools()
	if len(defs) != 1 || defs[0].ViewKind != tools.ViewDelegation {
		t.Fatalf("delegate_task ViewKind = %v, want ViewDelegation", defs)
	}
	groups := delegates{w.a}.Groups()
	if len(groups) != 1 || groups[0].Link == nil || groups[0].Link.ConfigSection == "" ||
		groups[0].Link.SlashCommand != "settings "+groups[0].Link.ConfigSection {
		t.Fatalf("delegate Groups = %+v, want a link to the delegation settings section and /settings opening it", groups)
	}

	r := w.run(t)
	ch := make(chan *agentv1.WatchResponse, 8)
	r.mu.Lock()
	r.watchers[ch] = nil
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.watchers, ch)
		r.mu.Unlock()
	}()

	payload, err := structpb.NewStruct(map[string]any{"status": "ok"})
	if err != nil {
		t.Fatal(err)
	}
	watched, err := w.a.SessionEvent(ctx, w.cfg.In("default"), w.id, "demo", "demo.updated", payload)
	if err != nil || !watched {
		t.Fatalf("SessionEvent = (%v, %v), want (true, nil)", watched, err)
	}
	select {
	case ev := <-ch:
		extEv := ev.GetExtensionEvent()
		if extEv == nil || extEv.GetExtension() != "demo" || extEv.GetName() != "demo.updated" ||
			extEv.GetEvent() != "updated" || extEv.GetAt() == nil {
			t.Fatalf("ExtensionEvent = %+v, want extension=demo name=demo.updated event=updated with At timestamp", extEv)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ExtensionEvent")
	}
}
