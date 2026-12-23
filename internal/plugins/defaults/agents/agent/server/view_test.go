package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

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
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// newTestAgent builds an Agent with the same base maps, locks, and lifecycle state that Register initializes, without requiring full registries.
func newTestAgent(t *testing.T, cfg *config.Config, stores *sessions.Registry) *Agent {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	a := &Agent{
		ctx:      ctx,
		cancel:   cancel,
		config:   cfg,
		sessions: stores,
		slots:    make(chan struct{}, compressionSlots),
		life:     newAgentLife(),
		runs:     map[string]*run{},
		tree:     newSpawnTree(),
		ended:    map[string]bool{},
		commands: map[string]*observing{},
		left:     map[string][]queued{},
		rechecks: make(chan struct{}, 1),
	}
	a.mu.Named("agent")
	a.ongoing.mu.Named("ongoing")
	a.listings.mu.Named("listings")
	a.async = newDelegations(a)
	return a
}

// viewStore creates an Agent backed by a temporary SQLite store and an owned "default" session.
func viewStore(t *testing.T) (*Agent, sessions.Store, *config.Config, string) {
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
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Own(t.Context(), session.GetId()); err != nil {
		t.Fatal(err)
	}
	return newTestAgent(t, cfg, &host.Registry), store, cfg, session.GetId()
}

// viewMessages generates count alternating user/assistant test messages prefixed with prefix-from..prefix-(from+count-1).
func viewMessages(prefix string, from, count int) []*sessionsv1.Message {
	out := make([]*sessionsv1.Message, count)
	for i := range out {
		role := sessionsv1.Role_ROLE_USER
		if (from+i)%2 == 1 {
			role = sessionsv1.Role_ROLE_ASSISTANT
		}
		out[i] = &sessionsv1.Message{Role: role, Text: fmt.Sprintf("%s-%d", prefix, from+i)}
	}
	return out
}

// viewedTexts returns the message texts in order.
func viewedTexts(messages []*sessionsv1.Message) []string {
	out := make([]string, len(messages))
	for i, m := range messages {
		out[i] = m.GetText()
	}
	return out
}

// viewAppend appends messages to session id or fails the test.
func viewAppend(t *testing.T, store sessions.Store, id string, messages ...*sessionsv1.Message) {
	t.Helper()
	if err := store.Append(t.Context(), id, messages...); err != nil {
		t.Fatal(err)
	}
}

// viewPeek runs Agent.peek from at or fails the test.
func viewPeek(t *testing.T, a *Agent, store sessions.Store, id string, at *viewCursor) viewLook {
	t.Helper()
	seen, err := a.peek(t.Context(), store, id, at)
	if err != nil {
		t.Fatal(err)
	}
	return seen
}

// TestPeekReadsOnlyWhatWasAppended checks initial full reads, no-op polls, incremental keyset pagination across pages, stored notices, and ErrNotFound.
func TestPeekReadsOnlyWhatWasAppended(t *testing.T) {
	a, store, _, id := viewStore(t)
	first := viewMessages("first", 0, 3)
	viewAppend(t, store, id, first...)
	seen := viewPeek(t, a, store, id, nil)
	if !seen.reset || !slices.Equal(viewedTexts(seen.messages), []string{"first-0", "first-1", "first-2"}) {
		t.Fatalf("initial peek read %q, reset=%v", viewedTexts(seen.messages), seen.reset)
	}
	if c := seen.cursor; !c.proven || c.whole || c.session != id || c.through != first[2].GetId() || c.edge == nil ||
		c.edge.Position != first[2].GetId() {
		t.Fatalf("unexpected initial cursor %+v", *c)
	}

	still := viewPeek(t, a, store, id, seen.cursor)
	if still.reset || len(still.messages) != 0 || still.cursor.through != seen.cursor.through || still.cursor.state != seen.cursor.state ||
		*still.cursor.edge != *seen.cursor.edge {
		t.Fatalf("idle peek read %q, reset=%v, cursor=%+v", viewedTexts(still.messages), still.reset, *still.cursor)
	}

	more := viewMessages("first", 3, 2)
	viewAppend(t, store, id, more...)
	added := viewPeek(t, a, store, id, still.cursor)
	if added.reset || !slices.Equal(viewedTexts(added.messages), []string{"first-3", "first-4"}) {
		t.Fatalf("incremental peek read %q, reset=%v", viewedTexts(added.messages), added.reset)
	}
	if c := added.cursor; !c.proven || c.through != more[1].GetId() || c.edge == nil || c.edge.Position != more[1].GetId() {
		t.Fatalf("unexpected incremental cursor %+v", *c)
	}

	// Verify multi-page append fetches all messages in order.
	burst := viewMessages("burst", 0, viewPage+5)
	viewAppend(t, store, id, burst...)
	paged := viewPeek(t, a, store, id, added.cursor)
	if paged.reset || !slices.Equal(viewedTexts(paged.messages), viewedTexts(burst)) {
		t.Fatalf("multi-page peek after %d appends read %d messages, reset=%v", len(burst), len(paged.messages), paged.reset)
	}
	if paged.cursor.through != burst[len(burst)-1].GetId() {
		t.Fatalf("multi-page peek stopped at row %d, want %d", paged.cursor.through, burst[len(burst)-1].GetId())
	}

	if err := store.Note(t.Context(), id, burst[len(burst)-1].GetId(), "a notice"); err != nil {
		t.Fatal(err)
	}
	noticed := viewPeek(t, a, store, id, paged.cursor)
	if noticed.reset || len(noticed.messages) != 0 || len(noticed.notes) != 1 || noticed.notes[0].Text != "a notice" ||
		noticed.notes[0].After != burst[len(burst)-1].GetId() {
		t.Fatalf("notice peek read %q, reset=%v, notes=%+v", viewedTexts(noticed.messages), noticed.reset, noticed.notes)
	}

	if _, err := a.peek(t.Context(), store, "no-such-session", nil); !errors.Is(err, sessions.ErrNotFound) {
		t.Fatalf("missing session peek returned %v, want ErrNotFound", err)
	}
}

// Non-append changes (reactions, unproven cursors, rewinds) trigger a full reset reload and restore a proven cursor.
func TestPeekReadsEverythingAgainAfterAnyOtherChange(t *testing.T) {
	a, store, _, id := viewStore(t)
	said := viewMessages("said", 0, 4)
	viewAppend(t, store, id, said...)
	seen := viewPeek(t, a, store, id, nil)
	all := []string{"said-0", "said-1", "said-2", "said-3"}

	if _, ok, err := store.React(t.Context(), id, said[1].GetId(), ":+1:", "user"); err != nil || !ok {
		t.Fatalf("store.React = %v, %v", ok, err)
	}
	reacted := viewPeek(t, a, store, id, seen.cursor)
	if !reacted.reset || !slices.Equal(viewedTexts(reacted.messages), all) {
		t.Fatalf("peek after reaction read %q, reset=%v", viewedTexts(reacted.messages), reacted.reset)
	}
	if reactions := reacted.messages[1].GetReactions(); len(reactions) != 1 || reactions[0].GetEmoji() != ":+1:" {
		t.Fatalf("unexpected reactions %v", reactions)
	}

	unproven := *reacted.cursor
	unproven.proven = false
	again := viewPeek(t, a, store, id, &unproven)
	if !again.reset || !slices.Equal(viewedTexts(again.messages), all) || !again.cursor.proven {
		t.Fatalf("unproven cursor peek read %q, reset=%v, proven=%v", viewedTexts(again.messages), again.reset,
			again.cursor.proven)
	}

	if _, err := store.Rewind(t.Context(), id, said[2].GetId()); err != nil {
		t.Fatal(err)
	}
	rewound := viewPeek(t, a, store, id, again.cursor)
	if !rewound.reset || !slices.Equal(viewedTexts(rewound.messages), []string{"said-0", "said-1"}) {
		t.Fatalf("peek after rewind read %q, reset=%v", viewedTexts(rewound.messages), rewound.reset)
	}
	if rewound.cursor.state == again.cursor.state {
		t.Fatalf("rewind did not update cursor state %+v", rewound.cursor.state)
	}
}

func TestCompactionCannotMoveAViewerIntoAnotherProfile(t *testing.T) {
	a, store, _, parent := viewStore(t)
	ctx := t.Context()
	_, _, revision, err := store.TranscriptMark(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Continue(ctx, parent, revision, &sessionsv1.Session{Profile: "other"}, viewMessages("summary", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	a.runs = map[string]*run{child.GetId(): {profile: "other"}}
	// A read stays on the session the request was allowed to open, as it was stored.
	if id, err := a.scopedTip(ctx, "default", parent); id != parent || err != nil {
		t.Fatalf("scopedTip returned %q, %v", id, err)
	}
	r, err := a.look(ctx, "default", parent)
	if err != nil || r == nil || !r.reading || r.sessionID() != parent {
		t.Fatalf("look returned %v, %v", r, err)
	}
	// A write is refused with where the session went, and never reaches the run in the other profile.
	refusal := "failed_precondition: This session continued in another profile. Open it there to keep going."
	if r, err := a.gate(ctx, "default", parent); r != nil || err == nil || err.Error() != refusal {
		t.Fatalf("gate returned %v, %v", r, err)
	}
	if r, err := a.run(parent); r != nil || err == nil || err.Error() != refusal {
		t.Fatalf("run returned %v, %v", r, err)
	}
}

// Compression lineages stay visible within MaxResumeMessages, keep incremental tip appends, and preserve prior full-lineage views after the limit is lowered.
func TestPeekShowsTheLineageWithinTheReopenLimit(t *testing.T) {
	a, store, cfg, parent := viewStore(t)
	ctx := t.Context()
	before := viewMessages("before", 0, 4)
	viewAppend(t, store, parent, before...)
	var carried []*sessionsv1.Message
	for _, m := range before[2:] {
		copied := proto.Clone(m).(*sessionsv1.Message)
		copied.Id, copied.Time = 0, nil
		carried = append(carried, copied)
	}
	_, _, revision, err := store.TranscriptMark(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Continue(ctx, parent, revision, &sessionsv1.Session{}, carried)
	if err != nil {
		t.Fatal(err)
	}
	id := child.GetId()
	viewAppend(t, store, id, viewMessages("after", 4, 1)...)

	seen := viewPeek(t, a, store, id, nil)
	whole := []string{"before-0", "before-1", "before-2", "before-3", "after-4"}
	if !seen.reset || !seen.cursor.whole || !slices.Equal(seen.cursor.lineage, []string{parent, id}) ||
		!slices.Equal(viewedTexts(seen.messages), whole) {
		t.Fatalf("initial lineage peek read %q, whole=%v, lineage=%q", viewedTexts(seen.messages), seen.cursor.whole, seen.cursor.lineage)
	}

	viewAppend(t, store, id, viewMessages("after", 5, 1)...)
	added := viewPeek(t, a, store, id, seen.cursor)
	if added.reset || !slices.Equal(viewedTexts(added.messages), []string{"after-5"}) || !added.cursor.whole {
		t.Fatalf("incremental continuation peek read %q, reset=%v", viewedTexts(added.messages), added.reset)
	}

	if err := cfg.Set(sessionsconfig.MaxResumeMessages, 3); err != nil {
		t.Fatal(err)
	}
	alone := viewPeek(t, a, store, id, nil)
	tip := []string{"before-2", "before-3", "after-4", "after-5"}
	if !alone.reset || alone.cursor.whole || !slices.Equal(viewedTexts(alone.messages), tip) {
		t.Fatalf("limited peek read %q, whole=%v", viewedTexts(alone.messages), alone.cursor.whole)
	}

	if _, ok, err := store.React(ctx, id, before[0].GetId(), ":+1:", "user"); err != nil || !ok {
		t.Fatalf("store.React on ancestor = %v, %v", ok, err)
	}
	kept := viewPeek(t, a, store, id, added.cursor)
	if !kept.reset || !kept.cursor.whole || !slices.Equal(viewedTexts(kept.messages), append(whole, "after-5")) {
		t.Fatalf("retained lineage peek read %q, whole=%v", viewedTexts(kept.messages), kept.cursor.whole)
	}
}

// viewProbe wraps a Store to simulate aborted pinned transactions or concurrent writes during unpinned reads.
type viewProbe struct {
	sessions.Store
	pinned bool
	broken int
	write  func()
	views  int
}

func (p *viewProbe) OneRead(ctx context.Context, read func(ctx context.Context) error) (bool, bool, error) {
	p.views++
	consistent, _, err := p.Store.OneRead(ctx, func(ctx context.Context) error {
		if err := read(ctx); err != nil {
			return err
		}
		if p.views <= p.broken && p.write != nil {
			p.write()
		}
		return nil
	})
	return consistent && p.views > p.broken, p.pinned, err
}

// Pinned read transactions retry up to viewReads times before returning ReasonStorageUnavailable.
func TestPeekReadsAPinnedViewAgainUntilItHolds(t *testing.T) {
	a, store, _, id := viewStore(t)
	viewAppend(t, store, id, viewMessages("said", 0, 2)...)
	probe := &viewProbe{Store: store, pinned: true}
	seen := viewPeek(t, a, probe, id, nil)
	if probe.views != 1 || !seen.reset || !seen.cursor.proven || !slices.Equal(viewedTexts(seen.messages), []string{"said-0", "said-1"}) {
		t.Fatalf("pinned peek read %q in %d views, proven=%v", viewedTexts(seen.messages), probe.views, seen.cursor.proven)
	}
	probe.views, probe.broken = 0, 3
	again := viewPeek(t, a, probe, id, nil)
	if probe.views != 4 || !again.cursor.proven || !slices.Equal(viewedTexts(again.messages), []string{"said-0", "said-1"}) {
		t.Fatalf("retried pinned peek read %q in %d views, proven=%v", viewedTexts(again.messages), probe.views,
			again.cursor.proven)
	}
	probe.views, probe.broken = 0, viewReads
	_, err := a.peek(t.Context(), probe, id, seen.cursor)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonStorageUnavailable || probe.views != viewReads {
		t.Fatalf("exhausted pinned peek failed with %v after %d views; want storage_unavailable after %d", err,
			probe.views, viewReads)
	}
}

// Unpinned views interrupted twice by concurrent writes return an unproven full read so the next poll reloads cleanly.
func TestPeekLeavesAnUnpinnedViewAWriteBrokeIntoUnproven(t *testing.T) {
	a, store, _, id := viewStore(t)
	viewAppend(t, store, id, viewMessages("said", 0, 2)...)
	probe := &viewProbe{Store: store}
	seen := viewPeek(t, a, probe, id, nil)
	landed := 2
	probe.views, probe.broken = 0, 1
	probe.write = func() {
		viewAppend(t, store, id, viewMessages("said", landed, 1)...)
		landed++
	}
	held := viewPeek(t, a, probe, id, seen.cursor)
	if probe.views != 2 || held.reset || !held.cursor.proven || !slices.Equal(viewedTexts(held.messages), []string{"said-2"}) {
		t.Fatalf("retried unpinned peek read %q in %d views, reset=%v, proven=%v", viewedTexts(held.messages), probe.views,
			held.reset, held.cursor.proven)
	}
	probe.views, probe.broken = 0, 2
	broken := viewPeek(t, a, probe, id, held.cursor)
	all := []string{"said-0", "said-1", "said-2", "said-3", "said-4"}
	if probe.views != 2 || !broken.reset || broken.cursor.proven || !slices.Equal(viewedTexts(broken.messages), all) {
		t.Fatalf("twice-broken unpinned peek read %q in %d views, reset=%v, proven=%v", viewedTexts(broken.messages), probe.views,
			broken.reset, broken.cursor.proven)
	}
	probe.views, probe.broken = 0, 0
	next := viewPeek(t, a, probe, id, broken.cursor)
	if probe.views != 1 || !next.reset || !next.cursor.proven || !slices.Equal(viewedTexts(next.messages), all) {
		t.Fatalf("recovery peek read %q in %d views, reset=%v, proven=%v", viewedTexts(next.messages), probe.views,
			next.reset, next.cursor.proven)
	}
}

// tipFaultStore wraps a sessions.Store to inject Tip failures and selective Get ErrNotFound responses for X074 tests.
type tipFaultStore struct {
	sessions.Store
	mu         sync.Mutex
	tipFails   int // >0 fails that many Tip calls, and <0 always fails
	tipErr     error
	missingIDs map[string]bool
}

func (s *tipFaultStore) Stores() map[string]sessions.Store {
	return map[string]sessions.Store{"sqlite": s}
}

func (s *tipFaultStore) Tip(ctx context.Context, id string) (string, error) {
	s.mu.Lock()
	fail := s.tipFails != 0
	if s.tipFails > 0 {
		s.tipFails--
	}
	err := s.tipErr
	s.mu.Unlock()
	if fail {
		if err == nil {
			err = errors.New("locked")
		}
		return "", err
	}
	return s.Store.Tip(ctx, id)
}

func (s *tipFaultStore) Get(ctx context.Context, id string) (*sessionsv1.Session, error) {
	s.mu.Lock()
	missing := s.missingIDs[id]
	s.mu.Unlock()
	if missing {
		return nil, sessions.ErrNotFound
	}
	return s.Store.Get(ctx, id)
}

func (s *tipFaultStore) failTips(count int, err error) {
	s.mu.Lock()
	s.tipFails, s.tipErr = count, err
	s.mu.Unlock()
}

func (s *tipFaultStore) hide(id string) {
	s.mu.Lock()
	if s.missingIDs == nil {
		s.missingIDs = map[string]bool{}
	}
	s.missingIDs[id] = true
	s.mu.Unlock()
}

// viewGrantProbe runs a test callback inside an HTTP request authenticated by a profile-scoped ticket.
type viewGrantProbe struct {
	mu  sync.Mutex
	run func(context.Context)
}

func (*viewGrantProbe) Mount(*connect.Server) {}

func (p *viewGrantProbe) Routes(mux *http.ServeMux, keyed func(http.Handler) http.Handler) {
	for _, prefix := range []string{"", "/p/{profile}"} {
		mux.Handle("GET "+prefix+"/v1/view-probe", keyed(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p.mu.Lock()
			run := p.run
			p.mu.Unlock()
			if run != nil {
				run(r.Context())
			}
			w.WriteHeader(http.StatusNoContent)
		})))
	}
}

// viewRig builds a full Agent (safe for watchSession and view) backed by a fault-injecting SQLite store
// and an owned session in profile "default".
func viewRig(t *testing.T) (*Agent, *tipFaultStore, *config.Config, *server.Server, *viewGrantProbe, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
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
	probe := &viewGrantProbe{}
	srv.Register(probe)

	providers := provider.New(cfg)
	providers.Register(ledgerSpecs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	wires.Register(&scripted{reply: "ok", arrived: make(chan string, 16)})
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }, providers.Kept, nil)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	checks := new(approvals.Registry)
	approvals.New(cfg, helpers, nil).Register(checks)

	a := Register(&srv.Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &slash.New().Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), new(hooks.Registry), new(projects.Registry), new(trajectories.Registry))

	for _, name := range []string{"default", "other"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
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
	wrapped := &tipFaultStore{Store: plain}
	host.Register(wrapped)

	session, err := wrapped.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	if err := wrapped.Own(t.Context(), session.GetId()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		a.Close()
		host.Close()
		cfg.Close()
	})
	return a, wrapped, cfg, srv, probe, session.GetId()
}

func continueParent(t *testing.T, store sessions.Store, parent, profile string) *sessionsv1.Session {
	t.Helper()
	_, _, revision, err := store.TranscriptMark(t.Context(), parent)
	if err != nil {
		t.Fatal(err)
	}
	child, err := store.Continue(t.Context(), parent, revision, &sessionsv1.Session{Profile: profile}, viewMessages("summary", 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	return child
}

// TestWatchOutlivesAFailedTipLookup covers X074 #1: watchSession survives an initial Tip failure
// and emits Continued on the retry timer without needing any store change, staying open until ctx is cancelled.
func TestWatchOutlivesAFailedTipLookup(t *testing.T) {
	a, store, _, _, _, parent := viewRig(t)
	ctx := t.Context()
	child := continueParent(t, store, parent, "default")
	parentSession, err := store.Get(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}

	store.failTips(1, errors.New("locked"))

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan *agentv1.WatchResponse, 64)
	done := make(chan error, 1)
	go func() {
		done <- a.watchSession(watchCtx, parentSession, "", true, replayCursor{}, func(ev *agentv1.WatchResponse) error {
			events <- ev
			return nil
		})
	}()

	deadline := time.After(5 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("watchSession returned before Continued arrived: %v", err)
		case ev := <-events:
			if ev.GetContinued() == child.GetId() {
				goto continued
			}
		case <-deadline:
			t.Fatal("timed out waiting for Continued event from retry timer")
		}
	}

continued:
	select {
	case err := <-done:
		t.Fatalf("watchSession exited right after Continued: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watchSession exit error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watchSession did not return after cancel")
	}
}

// TestViewRetriesAFailedTipLookupInTheLoop covers X074 #2: view retries a Tip failure triggered by
// a live compaction store change and delivers Continued without dropping the stream.
func TestViewRetriesAFailedTipLookupInTheLoop(t *testing.T) {
	a, store, _, _, _, parent := viewRig(t)
	ctx := t.Context()
	parentSession, err := store.Get(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}

	viewCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan *agentv1.WatchResponse, 64)
	done := make(chan error, 1)
	go func() {
		done <- a.view(viewCtx, parentSession, "", true, false, func(ev *agentv1.WatchResponse) error {
			events <- ev
			return nil
		})
	}()

	// Wait for the initial State snapshot so view is subscribed to store changes.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("view exited before initial state: %v", err)
		case ev := <-events:
			if ev.GetState() != nil {
				goto subscribed
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial view State event")
		}
	}

subscribed:
	store.failTips(1, errors.New("locked"))
	child := continueParent(t, store, parent, "default")

	deadline = time.After(5 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("view exited before Continued arrived: %v", err)
		case ev := <-events:
			if ev.GetContinued() == child.GetId() {
				goto followed
			}
		case <-deadline:
			t.Fatal("timed out waiting for Continued event after Tip retry")
		}
	}

followed:
	select {
	case err := <-done:
		t.Fatalf("view exited right after Continued: %v", err)
	default:
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("view exit error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("view did not exit after cancel")
	}
}

// TestReadsAnswerUnavailableWhenTheTipCannotBeRead covers X074 #3: scopedTip, look, gate, and run
// all return CodeUnavailable with the user-facing busy message and never expose raw store error text.
func TestReadsAnswerUnavailableWhenTheTipCannotBeRead(t *testing.T) {
	a, store, _, _, _, parent := viewRig(t)
	ctx := t.Context()
	_ = continueParent(t, store, parent, "default")
	store.failTips(-1, errors.New("locked"))

	const wantMsg = "The session store is busy, so the session could not be read. Try again."
	check := func(name string, err error) {
		t.Helper()
		if connect.CodeOf(err) != connect.CodeUnavailable {
			t.Errorf("%s code = %v (err=%v), want CodeUnavailable", name, connect.CodeOf(err), err)
		}
		if err == nil || !strings.Contains(err.Error(), wantMsg) {
			t.Errorf("%s error = %v, want message %q", name, err, wantMsg)
		}
		if err != nil && strings.Contains(err.Error(), "locked") {
			t.Errorf("%s leaked raw store error in %q", name, err.Error())
		}
	}

	_, err := a.scopedTip(ctx, "default", parent)
	check("scopedTip", err)
	_, err = a.look(ctx, "default", parent)
	check("look", err)
	_, err = a.gate(ctx, "default", parent)
	check("gate", err)
	_, err = a.run(parent)
	check("run", err)
}

// TestADeletedTipLeavesTheSessionAskedFor covers X074 #4: when the continuation child is missing from the store,
// scopedTip and look fall back cleanly to the requested parent session.
func TestADeletedTipLeavesTheSessionAskedFor(t *testing.T) {
	a, store, _, _, _, parent := viewRig(t)
	ctx := t.Context()
	child := continueParent(t, store, parent, "default")
	store.hide(child.GetId())

	gotID, err := a.scopedTip(ctx, "default", parent)
	if err != nil || gotID != parent {
		t.Fatalf("scopedTip = (%q, %v), want (%q, nil)", gotID, err, parent)
	}
	r, err := a.look(ctx, "default", parent)
	if err != nil || r == nil || !r.reading || r.sessionID() != parent {
		t.Fatalf("look = (%v, %v), want reading run for %q", r, err, parent)
	}
}

// TestWatchStaysOnTheSessionWhenItsContinuationCrossedProfiles covers X074 #5: when a continuation lands in another profile,
// watchSession delivers no Continued event and keeps emitting State/messages for the parent session.
func TestWatchStaysOnTheSessionWhenItsContinuationCrossedProfiles(t *testing.T) {
	a, store, _, _, _, parent := viewRig(t)
	ctx := t.Context()
	viewAppend(t, store, parent, viewMessages("parent-only", 0, 1)...)
	_ = continueParent(t, store, parent, "other")
	parentSession, err := store.Get(ctx, parent)
	if err != nil {
		t.Fatal(err)
	}

	watchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	events := make(chan *agentv1.WatchResponse, 64)
	done := make(chan error, 1)
	go func() {
		done <- a.watchSession(watchCtx, parentSession, "", true, replayCursor{}, func(ev *agentv1.WatchResponse) error {
			events <- ev
			return nil
		})
	}()

	var sawState, sawParentMsg bool
	deadline := time.After(5 * time.Second)
	for !(sawState && sawParentMsg) {
		select {
		case err := <-done:
			t.Fatalf("watchSession exited early: %v", err)
		case ev := <-events:
			if ev.GetContinued() != "" {
				t.Fatalf("unexpected Continued event %q across profiles", ev.GetContinued())
			}
			if st := ev.GetState(); st != nil {
				if st.GetProfile() != "default" || st.GetParentId() != "" {
					t.Fatalf("State event shifted away from parent: profile=%q parent_id=%q", st.GetProfile(), st.GetParentId())
				}
				sawState = true
			}
			if msg := ev.GetMessage(); msg != nil {
				if msg.GetText() == "summary-0" {
					t.Fatalf("unexpected child message %q delivered on parent watch", msg.GetText())
				}
				if msg.GetText() == "parent-only-0" {
					sawParentMsg = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for parent watch events (sawState=%v sawParentMsg=%v)", sawState, sawParentMsg)
		}
	}

	// Trigger a store change on parent to confirm the view loop also refuses to cross profiles.
	const updatedTitle = "stay on parent"
	if _, err := store.SetTitle(ctx, parent, updatedTitle, sessions.TitleUser); err != nil {
		t.Fatal(err)
	}
	deadline = time.After(5 * time.Second)
	for {
		select {
		case err := <-done:
			t.Fatalf("watchSession exited on parent title update: %v", err)
		case ev := <-events:
			if ev.GetContinued() != "" {
				t.Fatalf("unexpected Continued event %q after store change", ev.GetContinued())
			}
			if st := ev.GetState(); st != nil && (st.GetProfile() != "default" || st.GetParentId() != "") {
				t.Fatalf("State event shifted after update: profile=%q parent_id=%q", st.GetProfile(), st.GetParentId())
			}
			if ev.GetTitle() == updatedTitle {
				goto verified
			}
		case <-deadline:
			t.Fatal("timed out waiting for title update on parent watch")
		}
	}

verified:
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watchSession exit error = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("watchSession did not return after cancel")
	}
}

// TestViewEndsWhenTheSessionMovesOutOfReach covers X074 #6: a profile-scoped view returns CodeNotFound
// when the watched session is moved to a profile outside the connection's grant.
func TestViewEndsWhenTheSessionMovesOutOfReach(t *testing.T) {
	a, store, cfg, srv, probe, parent := viewRig(t)
	hosted, err := srv.Host(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hosted.Close)

	var issued server.TicketAnswer
	if err := server.Query(t.Context(), cfg.Dir(), server.VerbTicket, server.TicketAsk{
		Profile:  "default",
		Instance: srv.Instance(),
		Purpose:  server.PurposeNativeHTTP,
		Scope:    server.ScopeProfile,
	}, &issued); err != nil {
		t.Fatal(err)
	}

	ran := false
	var viewErr error
	probe.mu.Lock()
	probe.run = func(reqCtx context.Context) {
		ran = true
		if !server.Reaches(reqCtx, "default") || server.Reaches(reqCtx, "other") {
			t.Errorf("grant scope mismatch: reaches(default)=%v reaches(other)=%v", server.Reaches(reqCtx, "default"), server.Reaches(reqCtx, "other"))
			return
		}
		parentSession, err := store.Get(t.Context(), parent)
		if err != nil {
			t.Errorf("store.Get(parent): %v", err)
			return
		}
		events := make(chan *agentv1.WatchResponse, 64)
		done := make(chan error, 1)
		go func() {
			done <- a.view(reqCtx, parentSession, "", true, false, func(ev *agentv1.WatchResponse) error {
				events <- ev
				return nil
			})
		}()

		// Wait until view has emitted its initial State event and is watching store changes.
		deadline := time.After(5 * time.Second)
		for {
			select {
			case err := <-done:
				t.Errorf("view exited before Move: %v", err)
				return
			case ev := <-events:
				if ev.GetState() != nil {
					goto moveSession
				}
			case <-deadline:
				t.Error("timed out waiting for initial State event")
				return
			}
		}

	moveSession:
		if err := store.Move(t.Context(), parent, "other"); err != nil {
			t.Errorf("store.Move(parent, other): %v", err)
			return
		}
		select {
		case viewErr = <-done:
		case <-time.After(5 * time.Second):
			t.Error("timed out waiting for view to terminate after session moved out of reach")
		}
	}
	probe.mu.Unlock()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+hosted.Address()+"/p/default/v1/view-probe", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set(server.TicketHeader, issued.Ticket)
	req.Header.Set(server.ProfileHeader, "default")
	resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || !ran {
		t.Fatalf("probe status = %d (ran=%v), want 204", resp.StatusCode, ran)
	}
	if connect.CodeOf(viewErr) != connect.CodeNotFound ||
		!strings.Contains(viewErr.Error(), "This session moved to a profile this connection cannot open.") {
		t.Fatalf("view error after Move = %v, want CodeNotFound 'This session moved to a profile this connection cannot open.'", viewErr)
	}
}
