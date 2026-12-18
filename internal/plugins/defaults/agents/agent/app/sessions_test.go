package app

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1/sessionsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

type recordingAgentClient struct {
	agentv1connect.AgentServiceClient
	mu      sync.Mutex
	shuts   []*agentv1.ShutRequest
	cleared []*agentv1.ClearQueueRequest
	onClear func(*agentv1.ClearQueueRequest) error
}

func (r *recordingAgentClient) Shut(_ context.Context, req *agentv1.ShutRequest) (*agentv1.ShutResponse, error) {
	r.mu.Lock()
	r.shuts = append(r.shuts, req)
	r.mu.Unlock()
	return &agentv1.ShutResponse{}, nil
}

func (r *recordingAgentClient) ClearQueue(_ context.Context, req *agentv1.ClearQueueRequest) (*agentv1.ClearQueueResponse, error) {
	r.mu.Lock()
	r.cleared = append(r.cleared, req)
	fn := r.onClear
	r.mu.Unlock()
	if fn != nil {
		if err := fn(req); err != nil {
			return nil, err
		}
	}
	return &agentv1.ClearQueueResponse{}, nil
}

type recordingSessionClient struct {
	sessionsv1connect.SessionServiceClient
	mu        sync.Mutex
	stored    map[string]*sessionsv1.Session
	deleted   []*sessionsv1.DeleteRequest
	discarded []*sessionsv1.DiscardRequest
	onDelete  func(*sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error)
	onDiscard func(*sessionsv1.DiscardRequest) error
}

func (r *recordingSessionClient) Get(_ context.Context, req *sessionsv1.GetRequest) (*sessionsv1.GetResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stored[req.GetId()]
	if s == nil {
		return nil, connect.NewError(connect.CodeNotFound, "not found")
	}
	return &sessionsv1.GetResponse{Session: s}, nil
}

func (r *recordingSessionClient) Resolve(_ context.Context, req *sessionsv1.ResolveRequest) (*sessionsv1.ResolveResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stored[req.GetRef()]
	if s == nil {
		return nil, connect.NewError(connect.CodeNotFound, "not found")
	}
	return &sessionsv1.ResolveResponse{Session: s}, nil
}

func (r *recordingSessionClient) List(_ context.Context, req *sessionsv1.ListRequest) (*sessionsv1.ListResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	includeArchived := req.GetFilter().GetIncludeArchived()
	var out []*sessionsv1.Session
	for _, s := range r.stored {
		if s.GetArchived() && !includeArchived {
			continue
		}
		out = append(out, s)
	}
	return &sessionsv1.ListResponse{Sessions: out}, nil
}

func (r *recordingSessionClient) Discard(_ context.Context, req *sessionsv1.DiscardRequest) (*sessionsv1.DiscardResponse, error) {
	r.mu.Lock()
	r.discarded = append(r.discarded, req)
	fn := r.onDiscard
	r.mu.Unlock()
	if fn != nil {
		if err := fn(req); err != nil {
			return nil, err
		}
	}
	return &sessionsv1.DiscardResponse{SessionId: req.GetSession()}, nil
}

func (r *recordingSessionClient) Delete(_ context.Context, req *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
	r.mu.Lock()
	r.deleted = append(r.deleted, req)
	fn := r.onDelete
	if fn == nil {
		delete(r.stored, req.GetId())
		r.mu.Unlock()
		return &sessionsv1.DeleteResponse{Ids: []string{req.GetId()}}, nil
	}
	r.mu.Unlock()
	return fn(req)
}

func runCmdWork(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, sub := range msg {
			runCmdWork(sub)
		}
	}
}

func testDesk(t *testing.T, ctx context.Context, dir string) (*desk, *recordingAgentClient, *recordingSessionClient) {
	t.Helper()
	var kit *tui.Kit
	probe := tui.Screen{
		ID:      "probe",
		Actions: sessionsKeys,
		Where:   map[string]string{sessionsContext: "sessions"},
		Follows: map[string]func(*tui.Kit, string) tea.Cmd{
			"probe.kit": func(k *tui.Kit, _ string) tea.Cmd {
				kit = k
				return nil
			},
		},
	}
	if _, err := tui.New(ctx, []tui.Screen{probe}, tui.Options{
		Directory: dir,
		Settings:  map[string]string{"probe.kit": ""},
	}); err != nil {
		t.Fatalf("tui.New failed: %v", err)
	}
	if kit == nil {
		t.Fatal("probe screen did not receive kit")
	}
	kit.WM.SetSize(120, 40)
	kit.WM.AddWorkspace("1")
	agents := &recordingAgentClient{}
	sess := &recordingSessionClient{stored: map[string]*sessionsv1.Session{}}
	d := &desk{
		kit:       kit,
		agents:    agents,
		sessions:  sess,
		fresh:     map[string]bool{},
		numbers:   map[string]int{},
		owned:     map[string]bool{},
		kept:      map[string]*agentv1.LiveSession{},
		hidden:    map[string]bool{},
		ending:    map[string]bool{},
		releasing: map[string]context.CancelFunc{},
		familyID:  map[string]int{},
	}
	d.registry = newRegistry(d)
	d.voice = d.voicing(connect.NewClient(connectinprocess.New(connect.NewServer())), nil)
	t.Cleanup(func() { _ = d.Close() })
	return d, agents, sess
}

func TestRelocatedDoesNotHijackWindowWorkDir(t *testing.T) {
	base := t.TempDir()
	icebathDir := filepath.Join(base, "icebath")
	realmDir := filepath.Join(base, "realm")
	for _, dir := range []string{icebathDir, realmDir} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// Opening or reopening a session from another folder keeps kit.Env.WorkDir anchored to the launch folder.
	d, _, _ := testDesk(t, t.Context(), icebathDir)
	c := d.start(&sessionsv1.Session{Id: "s-realm", Directory: realmDir}, "default")
	c.log.state = &agentv1.State{Directory: realmDir, Mine: true}
	_ = c.relocated()
	if c.toward != "" {
		t.Fatalf("relocated() scheduled moveTo(%q) for a non-resumed session, want empty", c.toward)
	}
	if got := d.kit.Env.WorkDir(); got != icebathDir {
		t.Fatalf("WorkDir() = %q, want %q", got, icebathDir)
	}
	if got := c.workDir(); got != realmDir {
		t.Fatalf("c.workDir() = %q, want %q", got, realmDir)
	}
	if got := c.SpaceLabel(); got != "realm" {
		t.Fatalf("c.SpaceLabel() = %q, want %q", got, "realm")
	}

	// Explicit CLI resume (-r / -c) without --no-restore-cwd still moves the window directory to the resumed session.
	resumedCtx := sessions.WithResume(t.Context(), "s-realm")
	d2, _, _ := testDesk(t, resumedCtx, icebathDir)
	c2 := d2.start(&sessionsv1.Session{Id: "s-realm", Directory: realmDir}, "default")
	c2.log.state = &agentv1.State{Directory: realmDir, Mine: true}
	_ = c2.relocated()
	if c2.toward != realmDir {
		t.Fatalf("resumed session relocated() toward = %q, want %q", c2.toward, realmDir)
	}
}

func TestClosedChatReleasesIdleRun(t *testing.T) {
	dir := t.TempDir()
	d, agents, _ := testDesk(t, t.Context(), dir)

	// Closing a non-swapping idle chat releases the idle run on the server and forgets it from bar ownership.
	idle := d.start(&sessionsv1.Session{Id: "s-idle", ConversationId: "conv-idle", Profile: "default"}, "default")
	d.hold(idle)
	d.owned["s-idle"] = true
	d.kept["s-idle"] = &agentv1.LiveSession{SessionId: "s-idle", Mine: true}
	done := make(chan struct{})
	close(done)
	idle.watchDone = done

	runCmdWork(d.closed(idle))
	agents.mu.Lock()
	shuts := slices.Clone(agents.shuts)
	agents.mu.Unlock()
	if len(shuts) != 1 || shuts[0].GetSessionId() != "s-idle" || !shuts[0].GetIdle() {
		t.Fatalf("Shut calls after closing idle chat = %+v, want one Idle Shut for s-idle", shuts)
	}
	if d.owned["s-idle"] || d.kept["s-idle"] != nil {
		t.Fatalf("closed idle chat remained in owned/kept: owned=%v kept=%v", d.owned["s-idle"], d.kept["s-idle"])
	}

	// Closing a swapped chat or a busy chat does not shut the run down.
	swapped := d.start(&sessionsv1.Session{Id: "s-swap", Profile: "default"}, "default")
	swapped.swapping = true
	d.hold(swapped)
	runCmdWork(d.closed(swapped))

	busy := d.start(&sessionsv1.Session{Id: "s-busy", Profile: "default"}, "default")
	busy.log.busy = true
	d.hold(busy)
	runCmdWork(d.closed(busy))

	agents.mu.Lock()
	total := len(agents.shuts)
	agents.mu.Unlock()
	if total != 1 {
		t.Fatalf("Shut called %d times after swapped and busy closes, want 1", total)
	}
}

func TestSessionsBrowserAllowsDeletingOpenAndRunningSessions(t *testing.T) {
	dir := t.TempDir()
	d, _, sess := testDesk(t, t.Context(), dir)

	openSess := &sessionsv1.Session{Id: "s-open", ConversationId: "s-open", Profile: "default", Title: "Hello"}
	runSess := &sessionsv1.Session{Id: "s-run", ConversationId: "s-run", Profile: "default", Title: "Hello!"}
	idleSess := &sessionsv1.Session{Id: "s-idle", ConversationId: "s-idle", Profile: "default", Title: "Old"}
	sess.stored["s-open"] = openSess
	sess.stored["s-run"] = runSess
	sess.stored["s-idle"] = idleSess

	openChat := d.start(openSess, "default")
	d.hold(openChat)
	d.kit.WM.OpenHere(openChat)
	d.registry.live["s-open"] = &agentv1.LiveSession{SessionId: "s-open", Mine: true}
	d.registry.live["s-run"] = &agentv1.LiveSession{SessionId: "s-run", Mine: true}

	b := &browser{desk: d, from: openChat, ctx: t.Context()}
	b.list = cards.NewList(d.kit.Env, cards.ListSpec{
		Title:   "Sessions",
		Key:     "sessions",
		Context: cards.HubContext,
		Shared:  []string{sessionsContext},
		Primary: "hub.use",
		Pick:    true,
		Columns: sessionColumns,
		Rows:    func() [][]string { return [][]string{{"Hello"}} },
	})
	b.hub = d.kit.Hub("sessions", b.list)

	// Open, running, and idle sessions all offer direct deletion right after open/focus.
	for name, row := range map[string]listing{
		"open":    {session: openSess},
		"running": {session: runSess},
		"idle":    {session: idleSess},
	} {
		hints := b.hints(row)
		if len(hints) < 2 || hints[1].Action != "agent.sessions.delete" {
			t.Errorf("%s session hints = %+v, want agent.sessions.delete at index 1", name, hints)
		}
	}

	// Confirming deletion of an open session calls sessions.Delete and closeDeleted replaces the last open window with a draft.
	b.delete(listing{session: openSess})
	_, confirmCmd := b.list.Update(wm.ActionMsg{ID: "confirm.yes"})
	runCmdWork(confirmCmd)

	sess.mu.Lock()
	deleted := slices.Clone(sess.deleted)
	sess.mu.Unlock()
	if len(deleted) != 1 || deleted[0].GetId() != "s-open" {
		t.Fatalf("Delete requests = %+v, want one Delete for s-open", deleted)
	}

	_, nextFrom := d.closeDeleted(map[string]bool{"s-open": true}, b.from)
	if nextFrom == nil || nextFrom == openChat || nextFrom.id != "" || !d.kit.WM.Has(nextFrom.Key()) {
		t.Fatalf("closeDeleted returned nextFrom=%v, want fresh draft replacement in WM", nextFrom)
	}
	if d.showing("s-open") != nil {
		t.Fatal("deleted session is still shown in an open chat window")
	}
}

func TestDeleteSessionClearsUnknownExecutionAndQueuedPrompts(t *testing.T) {
	if got := refusedSessionID("work on session sub-1 stopped without a known outcome", "root"); got != "sub-1" {
		t.Fatalf("refusedSessionID(unknown) = %q, want sub-1", got)
	}
	if got := refusedSessionID("session s-queued has work running", "root"); got != "s-queued" {
		t.Fatalf("refusedSessionID(busy) = %q, want s-queued", got)
	}
	if got := refusedSessionID("unrelated detail", "root"); got != "root" {
		t.Fatalf("refusedSessionID(fallback) = %q, want root", got)
	}

	// Unknown interrupted turns on the session or a child are discarded and fences refreshed before retrying Delete.
	d, agents, sess := testDesk(t, t.Context(), t.TempDir())
	parent := &sessionsv1.Session{Id: "s-parent", Profile: "default", Archived: true, RuntimeRevision: 10, RuntimeGeneration: 1}
	sess.stored["s-parent"] = parent
	unknownCleared := false
	sess.onDiscard = func(req *sessionsv1.DiscardRequest) error {
		if req.GetSession() == "s-child" {
			unknownCleared = true
			sess.mu.Lock()
			sess.stored["s-parent"] = &sessionsv1.Session{Id: "s-parent", Profile: "default", Archived: true, RuntimeRevision: 11, RuntimeGeneration: 1}
			sess.mu.Unlock()
		}
		return nil
	}
	sess.onDelete = func(req *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
		if !unknownCleared {
			return nil, fault.Refuse(fault.ReasonUnknownExecution, "session_id", "work on session s-child stopped without a known outcome").Unwrap()
		}
		if req.GetExpectedRevision() != 11 {
			t.Fatalf("retried Delete revision = %d, want 11", req.GetExpectedRevision())
		}
		return &sessionsv1.DeleteResponse{Ids: []string{"s-parent", "s-child"}}, nil
	}

	resp, err := d.deleteSession(t.Context(), parent, "s-parent", "default")
	if err != nil {
		t.Fatalf("deleteSession failed after unknown execution: %v", err)
	}
	if !slices.Equal(resp.GetIds(), []string{"s-parent", "s-child"}) {
		t.Fatalf("deleted IDs = %v, want [s-parent s-child]", resp.GetIds())
	}
	if len(sess.discarded) != 1 || sess.discarded[0].GetSession() != "s-child" {
		t.Fatalf("Discard requests = %+v, want one Discard for s-child", sess.discarded)
	}

	// Stale queued prompts are cleared and Delete retried; if a turn is genuinely running, the idle run is released and the error returned.
	d2, agents2, sess2 := testDesk(t, t.Context(), t.TempDir())
	queuedSess := &sessionsv1.Session{Id: "s-queued", Profile: "default", RuntimeRevision: 3, RuntimeGeneration: 1}
	sess2.stored["s-queued"] = queuedSess
	queueCleared := false
	agents2.onClear = func(req *agentv1.ClearQueueRequest) error {
		queueCleared = req.GetSessionId() == "s-queued"
		return nil
	}
	sess2.onDelete = func(req *sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
		if !queueCleared {
			return nil, fault.Refuse(fault.ReasonSessionBusy, "session_id", "session s-queued has work running").Unwrap()
		}
		return &sessionsv1.DeleteResponse{Ids: []string{"s-queued"}}, nil
	}
	if _, err := d2.deleteSession(t.Context(), queuedSess, "s-queued", "default"); err != nil {
		t.Fatalf("deleteSession failed after clearing queued prompts: %v", err)
	}
	if len(agents2.cleared) != 1 || agents2.cleared[0].GetSessionId() != "s-queued" {
		t.Fatalf("ClearQueue requests = %+v, want one for s-queued", agents2.cleared)
	}
	if len(agents2.shuts) != 0 {
		t.Fatalf("Shut requests after successful delete = %+v, want none", agents2.shuts)
	}

	// A persistently busy session returns the refusal error and issues an Idle Shut cleanup for the loaded run.
	d3, agents3, sess3 := testDesk(t, t.Context(), t.TempDir())
	busySess := &sessionsv1.Session{Id: "s-live", Profile: "default", RuntimeRevision: 4, RuntimeGeneration: 1}
	sess3.stored["s-live"] = busySess
	sess3.onDelete = func(*sessionsv1.DeleteRequest) (*sessionsv1.DeleteResponse, error) {
		return nil, fault.Refuse(fault.ReasonSessionBusy, "session_id", "session s-live has work running").Unwrap()
	}
	if _, err := d3.deleteSession(t.Context(), busySess, "s-live", "default"); err == nil {
		t.Fatal("deleteSession succeeded on persistently busy session, want refusal")
	}
	if len(agents3.cleared) != 1 || len(agents3.shuts) != 1 || !agents3.shuts[0].GetIdle() {
		t.Fatalf("cleared=%+v shuts=%+v, want one ClearQueue and one Idle Shut cleanup", agents3.cleared, agents3.shuts)
	}
	_ = agents
}

func TestSessionsBrowserEmptyStateOffersArchivedDirectly(t *testing.T) {
	d, _, sess := testDesk(t, t.Context(), t.TempDir())
	sess.stored["s-arch"] = &sessionsv1.Session{Id: "s-arch", Profile: "default", Title: "Old game", Archived: true}

	b := &browser{desk: d}
	b.open("")
	t.Cleanup(func() { b.hub.Update(wm.ClosedMsg{}) })
	b.take(nil, scopeAll, true, nil)

	if hint := b.archivedHint(); hint.Label != "archived" {
		t.Fatalf("archivedHint() = %+v, want label archived when only archived sessions exist", hint)
	}
	if got := b.list.View(100, 12); !strings.Contains(got, "Choose Archived to view archived sessions.") {
		t.Fatalf("empty browser view missing Archived guidance:\n%s", got)
	}
	_ = b.showArchived()
	if b.scope != scopeArchived {
		t.Fatalf("scope after showArchived() = %v, want scopeArchived", b.scope)
	}
}
