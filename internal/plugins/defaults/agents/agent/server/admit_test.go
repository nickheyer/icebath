package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	"github.com/lotekrelay/icebath/v2/internal/languages"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	runs "github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/lotekrelay/icebath/v2/internal/sessions/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/lotekrelay/icebath/v2/internal/sessions/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions/workers"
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
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/lang"
)

// within bounds test waits so a missing turn or notice fails instead of hanging.
const within = 30 * time.Second

// ledgerSpecs declares the acme provider for these tests.
type ledgerSpecs struct{}

func (ledgerSpecs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

// scripted is a mock transport with test-controlled responses and blocking gate.
type scripted struct {
	mu      sync.Mutex
	gate    chan struct{}
	reply   string
	failure error
	refuse  bool
	asked   []string
	systems []string
	arrived chan string
	// Requests that belong to no session, such as a helper model's or a one-shot's
	helped int
}

func (w *scripted) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return scriptedClient{wire: w, route: route}, nil
	}}
}

type scriptedClient struct {
	wire  *scripted
	route provider.Route
}

func (c scriptedClient) Route() provider.Route { return c.route }

func (c scriptedClient) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		c.wire.mu.Lock()
		c.wire.helped++
		c.wire.mu.Unlock()
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	last, system := "", ""
	for _, message := range request.Messages {
		switch message.GetRole() {
		case sessionsv1.Role_ROLE_USER:
			last = message.GetText()
		case sessionsv1.Role_ROLE_SYSTEM:
			system += message.GetText()
		}
	}
	w := c.wire
	w.mu.Lock()
	w.asked, w.systems = append(w.asked, last), append(w.systems, system)
	gate := w.gate
	w.mu.Unlock()
	select {
	case w.arrived <- last:
	default:
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	w.mu.Lock()
	reply, failure, refuse := w.reply, w.failure, w.refuse
	w.mu.Unlock()
	switch {
	case failure != nil:
		return nil, failure
	case refuse:
		return nil, &provider.APIError{Provider: c.route.Provider, Model: request.Model, Kind: provider.ErrContentFilter, Message: "flagged as unsafe"}
	}
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: reply}, FinishReason: "stop"}, nil
}

// hold blocks session requests until the returned release function is called.
func (w *scripted) hold() func() {
	gate := make(chan struct{})
	w.mu.Lock()
	w.gate = gate
	w.mu.Unlock()
	return sync.OnceFunc(func() {
		w.mu.Lock()
		if w.gate == gate {
			w.gate = nil
		}
		w.mu.Unlock()
		close(gate)
	})
}

// answer configures subsequent requests to return reply, fail with failure, or simulate a content filter refusal.
func (w *scripted) answer(reply string, failure error, refuse bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reply, w.failure, w.refuse = reply, failure, refuse
}

// next waits for the next session request and returns its last user message text.
func (w *scripted) next(t *testing.T) string {
	t.Helper()
	select {
	case text := <-w.arrived:
		return text
	case <-time.After(within):
		t.Fatal("no request reached the provider")
	}
	return ""
}

// count returns the number of session requests sent to the provider.
func (w *scripted) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.asked)
}

// lastSystem returns the system prompt from the most recent session request.
func (w *scripted) lastSystem() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.systems) == 0 {
		return ""
	}
	return w.systems[len(w.systems)-1]
}

// faulty wraps the SQLite store with a faultyLedger for injecting admission errors.
type faulty struct {
	sessions.Store
	ledger *faultyLedger
}

func (f *faulty) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": f} }

func (f *faulty) Ledger() authority.Admissions { return f.ledger }

func (f *faulty) Workers() workers.Executions {
	return faultyWorkers{Executions: f.Store.Workers(), ledger: f.ledger}
}

// faultyWorkers wraps execution claims to inject faultyLedger refusals and record started turn kinds.
type faultyWorkers struct {
	workers.Executions
	ledger *faultyLedger
}

func (w faultyWorkers) ClaimTurn(ctx context.Context, reserve workers.Reserve, session string, kind workers.Kind,
	gate authority.Gate) (*authority.ClaimedAdmission, bool, workers.Scope, error) {
	if err := w.ledger.claiming(session); err != nil {
		return nil, false, workers.Scope{}, err
	}
	claimed, moved, scope, err := w.Executions.ClaimTurn(ctx, reserve, session, kind, gate)
	if claimed != nil {
		w.ledger.started(kind)
	}
	return claimed, moved, scope, err
}

func (w faultyWorkers) StartTurn(ctx context.Context, epoch authority.Epoch, execution, session string, kind workers.Kind,
	secret string) (workers.Record, error) {
	record, err := w.Executions.StartTurn(ctx, epoch, execution, session, kind, secret)
	if err == nil {
		w.ledger.started(kind)
	}
	return record, err
}

// faultyLedger wraps the admission ledger to inject Settle, Reclaim, and Claim errors.
type faultyLedger struct {
	authority.Admissions
	mu       sync.Mutex
	settle   error
	reclaim  error
	refusals int
	claims   int
	// Execution kinds of turns started on the store, in order.
	kinds []workers.Kind
}

// started records the execution kind of a started turn.
func (l *faultyLedger) started(kind workers.Kind) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kinds = append(l.kinds, kind)
}

// startedKinds returns the recorded execution kinds in order.
func (l *faultyLedger) startedKinds() []workers.Kind {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.kinds)
}

// failing configures errors returned by Settle and Reclaim.
func (l *faultyLedger) failing(settle, reclaim error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settle, l.reclaim = settle, reclaim
}

// refuse configures the next claims count to fail with an unknown-execution refusal.
func (l *faultyLedger) refuse(claims int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusals = claims
}

// claimed returns the total number of claim attempts.
func (l *faultyLedger) claimed() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.claims
}

// claiming increments claim count and returns a refusal while refusals remain.
func (l *faultyLedger) claiming(session string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.claims++
	if l.refusals == 0 {
		return nil
	}
	l.refusals--
	return &fault.UnknownExecution{Entity: "session", ID: session, Field: "session_id",
		Detail: "conversation work was interrupted and awaits resolution"}
}

func (l *faultyLedger) Claim(ctx context.Context, epoch authority.Epoch, session string, gate authority.Gate,
	head authority.QueueHead) (*authority.ClaimedAdmission, bool, error) {
	if err := l.claiming(session); err != nil {
		return nil, false, err
	}
	return l.Admissions.Claim(ctx, epoch, session, gate, head)
}

func (l *faultyLedger) Settle(ctx context.Context, fence authority.Fence, admission string, outcome authority.AdmissionOutcome, result any,
	transfers map[string]bool, boundary *authority.TurnBoundary) (authority.Admission, error) {
	l.mu.Lock()
	failure := l.settle
	l.mu.Unlock()
	if failure != nil {
		return authority.Admission{}, failure
	}
	return l.Admissions.Settle(ctx, fence, admission, outcome, result, transfers, boundary)
}

func (l *faultyLedger) Reclaim(ctx context.Context, epoch authority.Epoch, admission string) (authority.Admission, authority.Fence, error) {
	l.mu.Lock()
	failure := l.reclaim
	l.mu.Unlock()
	if failure != nil {
		return authority.Admission{}, authority.Fence{}, failure
	}
	return l.Admissions.Reclaim(ctx, epoch, admission)
}

// ledgerRig holds an isolated test agent, SQLite store, scripted transport, and session.
type ledgerRig struct {
	a     *Agent
	cfg   *config.Config
	store sessions.Store
	wire  *scripted
	id    string
	// Closes the agent once during the test or cleanup.
	shut func()
	// Optional ledger fault injector (nil for normal behavior).
	faults *faultyLedger
}

// ledgered creates a test rig, optionally wrapping its store ledger with faultyLedger.
func ledgered(t *testing.T, faults bool) *ledgerRig {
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
	rig := &ledgerRig{cfg: cfg, wire: &scripted{reply: "ok", arrived: make(chan string, 256)}}
	providers := provider.New(cfg)
	providers.Register(ledgerSpecs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	wires.Register(rig.wire)
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } }, providers.Kept, nil)
	catalog := models.New(cfg, &providers.Registry)
	helpers := auxiliary.New(cfg, &providers.Registry, catalog, nil)
	checks := new(approvals.Registry)
	approvals.New(cfg, helpers, nil).Register(checks)
	rig.a = Register(&server.New(cfg).Registry, cfg, &providers.Registry, &wires.Registry, &creds.Registry, &catalog.Registry, &toolset.Registry,
		&host.Registry, &slash.New().Registry, &helpers.Registry, &prompt.New().Registry, checks, new(web.Registry), new(skills.Registry),
		&contexts.New(cfg, &toolset.Registry).Registry, new(terminal.Registry), new(worktrees.Registry), new(delegation.Registry),
		new(botdesktop.Registry), new(hooks.Registry), new(projects.Registry), new(trajectories.Registry))
	rig.shut = sync.OnceFunc(func() { rig.a.Close() })
	t.Cleanup(func() {
		rig.shut()
		host.Close()
		cfg.Close()
	})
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
	// Set the provider's default model and context override so requests do not query the remote catalog.
	// One write for every setting, and a session store that does not wait for the disk, as in newWindowRig.
	if err := settings.SetAll(map[string]any{
		providerconfig.Key + ".acme." + providerconfig.DefaultModel: "a1",
		modelsconfig.Overrides: map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
			modelsconfig.OverrideContext: 128000}}},
		agentconfig.BusyInputMode: agentconfig.BusyQueue,
		agentconfig.BusyChatMode:  agentconfig.BusyQueue,
		sqliteconfig.Synchronous:  "OFF",
	}); err != nil {
		t.Fatal(err)
	}
	if faults {
		plain, err := host.Current()
		if err != nil {
			t.Fatal(err)
		}
		rig.faults = &faultyLedger{Admissions: plain.Ledger()}
		host.Register(&faulty{Store: plain, ledger: rig.faults})
	}
	store, err := host.Current()
	if err != nil {
		t.Fatal(err)
	}
	session, err := store.Create(t.Context(), &sessionsv1.Session{Directory: dir, Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	rig.store, rig.id = store, session.GetId()
	return rig
}

// run returns the agent run for the test session.
func (g *ledgerRig) run(t *testing.T) *run {
	t.Helper()
	r, err := g.a.run(g.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// local returns the local client principal for this process.
func (g *ledgerRig) local() authority.Principal {
	return authority.PrincipalLocal.With(g.a.sessions.Key())
}

// admit records an input with payload for principal under the current epoch and returns its row.
func (g *ledgerRig) admit(t *testing.T, principal authority.Principal, payload map[string]any) authority.Admission {
	t.Helper()
	ctx := t.Context()
	epoch, err := ledgerEpoch(ctx, g.store)
	if err != nil {
		t.Fatal(err)
	}
	row, created, err := g.store.Ledger().Admit(ctx, authority.Input{Epoch: epoch, Principal: principal, Session: g.id,
		Request: authority.RequestID(""), Payload: payload})
	if err != nil || !created {
		t.Fatalf("input %v was not admitted: %v", payload, err)
	}
	return row
}

// claim admits and claims a text input for the local principal and returns the claim.
func (g *ledgerRig) claim(t *testing.T, text string) *turnClaim {
	t.Helper()
	return g.claimWith(t, map[string]any{"text": text})
}

// cut admits, claims, and marks an input unknown to simulate an interrupted turn.
func (g *ledgerRig) cut(t *testing.T, payload map[string]any) authority.Admission {
	t.Helper()
	text, _ := payload["text"].(string)
	c := g.claimWith(t, payload)
	if _, err := g.store.Ledger().MarkUnknown(t.Context(), c.fence, c.admission, nil); err != nil {
		t.Fatalf("turn for %q was not marked unknown: %v", text, err)
	}
	return g.row(t, c.admission)
}

// claimWith admits and claims payload for the local principal.
func (g *ledgerRig) claimWith(t *testing.T, payload map[string]any) *turnClaim {
	t.Helper()
	ctx := t.Context()
	row := g.admit(t, g.local(), payload)
	epoch, err := ledgerEpoch(ctx, g.store)
	if err != nil {
		t.Fatal(err)
	}
	claimed, _, err := g.store.Ledger().Claim(ctx, epoch, g.id, nil, authority.HeadAt(row.ID))
	if err != nil || claimed == nil {
		t.Fatalf("input %v was not claimed: %v", payload, err)
	}
	return &turnClaim{key: keyOf(row), admission: row.ID, fence: claimed.Fence(), mark: claimed.TranscriptMark, seq: claimed.Seq}
}

// row returns the admission ledger row for id.
func (g *ledgerRig) row(t *testing.T, id string) authority.Admission {
	t.Helper()
	found, err := g.store.Ledger().Get(t.Context(), id)
	if err != nil || found == nil {
		t.Fatalf("missing ledger row %s: %v", id, err)
	}
	return *found
}

// rows returns all admission ledger rows for the session in order.
func (g *ledgerRig) rows(t *testing.T) []authority.Admission {
	t.Helper()
	rows, err := g.store.Ledger().List(t.Context(), g.id, false)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// until waits for store updates until done returns true on the ledger rows.
func (g *ledgerRig) until(t *testing.T, what string, done func(rows []authority.Admission) bool) []authority.Admission {
	t.Helper()
	changes, stop := g.store.Subscribe()
	defer stop()
	deadline := time.After(within)
	for {
		rows := g.rows(t)
		if done(rows) {
			return rows
		}
		select {
		case <-changes:
		case <-deadline:
			t.Fatalf("ledger never matched %s: %s", what, described(rows))
		}
	}
}

// settled returns a predicate checking whether the row with text is terminal with outcome.
func settled(text string, outcome authority.AdmissionOutcome) func(rows []authority.Admission) bool {
	return func(rows []authority.Admission) bool {
		row := saying(rows, text)
		return row != nil && row.Status == authority.AdmissionTerminal && row.Outcome == outcome
	}
}

// saying returns the first row matching text, or nil if absent.
func saying(rows []authority.Admission, text string) *authority.Admission {
	at := slices.IndexFunc(rows, func(row authority.Admission) bool { return textIn(row.Payload) == text })
	if at < 0 {
		return nil
	}
	return &rows[at]
}

// described formats ledger rows for test failure output.
func described(rows []authority.Admission) string {
	var out []string
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%q %s %s attempts %d by %s", textIn(row.Payload), row.Status, row.Outcome, row.Attempts, row.Principal))
	}
	return "[" + strings.Join(out, "; ") + "]"
}

// watching subscribes to run watch events for the duration of the test.
func watching(t *testing.T, r *run) <-chan *agentv1.WatchResponse {
	t.Helper()
	events := make(chan *agentv1.WatchResponse, 1<<14)
	r.mu.Lock()
	r.watchers[events] = nil
	r.mu.Unlock()
	t.Cleanup(func() {
		r.mu.Lock()
		delete(r.watchers, events)
		r.mu.Unlock()
	})
	return events
}

// heard waits for a notice event matching text.
func heard(t *testing.T, events <-chan *agentv1.WatchResponse, text string) {
	t.Helper()
	deadline := time.After(within)
	var told []string
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("watch stream closed before notice %q, saw %q", text, told)
			}
			if notice := noticeText(event); notice != "" {
				if notice == text {
					return
				}
				told = append(told, notice)
			}
		case <-deadline:
			t.Fatalf("never received notice %q, saw %q", text, told)
		}
	}
}

// quiet waits until the run publishes a non-busy event.
func quiet(t *testing.T, events <-chan *agentv1.WatchResponse) {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("watch stream closed before idle event")
			}
			if busy, ok := event.GetEvent().(*agentv1.WatchResponse_Busy); ok && !busy.Busy {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for idle event")
		}
	}
}

// turnOver waits for the turn associated with tk to finish.
func turnOver(t *testing.T, tk *ticket) turnEnd {
	t.Helper()
	select {
	case end := <-tk.ended:
		return end
	case <-time.After(within):
		t.Fatal("timed out waiting for turn to finish")
	}
	return turnEnd{}
}

// queuedTexts returns the text of each message currently in the run's queue.
func queuedTexts(r *run) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, q := range r.queue {
		out = append(out, q.text)
	}
	return out
}

// TestEntrancesNameTheSenderOfAnInput verifies principal mapping and input key parsing across surfaces.
func TestEntrancesNameTheSenderOfAnInput(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	local := rig.local()
	for _, c := range []struct {
		message writing
		want    authority.Principal
	}{
		{writing{}, ""},
		{writing{surface: "tui"}, local},
		{writing{surface: "acp"}, local},
		{writing{surface: " Telegram ", picks: true}, authority.PrincipalMessaging.With("telegram")},
	} {
		if got := rig.a.principalFor(c.message); got != c.want {
			t.Errorf("principalFor(%q, picks=%v) = %q, want %q", c.message.surface, c.message.picks, got, c.want)
		}
	}
	r.mu.Lock()
	first := rig.a.principalOf(r)
	r.principal = authority.PrincipalMessaging.With("telegram")
	later := rig.a.principalOf(r)
	r.mu.Unlock()
	if first != local || later != authority.PrincipalMessaging.With("telegram") {
		t.Errorf("principalOf = %q before surface set, %q after", first, later)
	}
	key := inputKey(local, "request-1")
	if principal, request, ok := keyed(key); !ok || principal != local || request != "request-1" {
		t.Errorf("keyed(%q) = %q, %q, %v", key, principal, request, ok)
	}
	if keyOf(authority.Admission{Principal: local, Request: "request-1"}) != key {
		t.Error("keyOf(row) did not match inputKey")
	}
	for _, text := range []string{"no separator", "\x00request-1", string(local) + "\x00", ""} {
		if _, _, ok := keyed(text); ok {
			t.Errorf("keyed(%q) unexpectedly succeeded", text)
		}
	}
}

// TestAdmittedPayloadsKeepWhatARunAsks verifies payload serialization and isolation for per-run settings and skills.
func TestAdmittedPayloadsKeepWhatARunAsks(t *testing.T) {
	rig := ledgered(t, false)
	if got := payloadOf("plain text", nil, byline{}); len(got) != 1 || got["text"] != "plain text" {
		t.Fatalf("plain payload = %v", got)
	}
	asked := &wants{settings: map[string]any{agentconfig.ChatInstructions: "Answer in French.", agentconfig.MaxTurns: 3},
		skills: []string{"notes", "trips"}}
	payload := payloadOf("with settings", asked, byline{})
	// Payload stores clones so mutating the caller's request does not alter stored data.
	asked.settings[agentconfig.ChatInstructions] = "changed"
	asked.skills[0] = "changed"
	stored := rig.row(t, rig.admit(t, rig.local(), payload).ID)
	if textIn(stored.Payload) != "with settings" {
		t.Errorf("stored text = %q, want %q", textIn(stored.Payload), "with settings")
	}
	back := wantsIn(stored.Payload)
	if back == nil || back.settings[agentconfig.ChatInstructions] != "Answer in French." || back.settings[agentconfig.MaxTurns] != float64(3) ||
		!slices.Equal(back.skills, []string{"notes", "trips"}) || back.routed {
		t.Fatalf("wantsIn(stored) = %+v", back)
	}
	routed := rig.row(t, rig.admit(t, rig.local(), payloadOf("with a model", &wants{settings: map[string]any{agentconfig.Model: "model-b"}}, byline{})).ID)
	if back := wantsIn(routed.Payload); back == nil || !back.routed || len(back.skills) != 0 {
		t.Errorf("wantsIn(routed) = %+v", back)
	}
	plain := rig.row(t, rig.admit(t, rig.local(), payloadOf("plain text", nil, byline{})).ID)
	if back := wantsIn(plain.Payload); back != nil {
		t.Errorf("wantsIn(plain) = %+v, want nil", back)
	}
	if textIn(nil) != "" {
		t.Error("textIn(nil) != empty")
	}
}

// TestInputsAreAdmittedForTheirSender verifies admission principals and completion settlement across window, chat, and command inputs.
func TestInputsAreAdmittedForTheirSender(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "from the window", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("window turn ended with %q, %v", end.reply, end.err)
	}
	// Settlement must be persisted before turn completion is signaled.
	window := saying(rig.rows(t), "from the window")
	if window == nil || window.Principal != rig.local() || window.Status != authority.AdmissionTerminal ||
		window.Outcome != authority.OutcomeCompleted || window.Attempts != 1 || window.Generation < 1 {
		t.Fatalf("window row = %s", described(rig.rows(t)))
	}
	result, err := rig.store.Ledger().SettledResult(ctx, window.ID, nil)
	if err != nil || result == nil {
		t.Fatalf("missing settled result: %v", err)
	}
	if inner, _ := result.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "ok" {
		t.Errorf("settled result = %v", result.Result)
	}
	r.mu.Lock()
	running := r.claimed
	r.mu.Unlock()
	if running != nil {
		t.Errorf("run still has claim %s after completion", running.admission)
	}
	chat := authority.PrincipalMessaging.With("telegram")
	if err := rig.a.Chats().Send(ctx, rig.id, gateway.Said{Text: "from the chat", ID: "c1", Platform: "Telegram"}); err != nil {
		t.Fatal(err)
	}
	rows := rig.until(t, "chat message settled", settled("from the chat", authority.OutcomeCompleted))
	if row := saying(rows, "from the chat"); row.Principal != chat || row.Attempts != 1 {
		t.Errorf("chat row = %s", described(rows))
	}
	if _, err := rig.a.QueueMessage(ctx, rig.id, "from a command"); err != nil {
		t.Fatal(err)
	}
	rows = rig.until(t, "command message settled", settled("from a command", authority.OutcomeCompleted))
	if row := saying(rows, "from a command"); row.Principal != chat {
		t.Errorf("command principal = %q, want %q", row.Principal, chat)
	}
}

// TestARunsMessageIsAdmittedWithItsSettings verifies per-run settings and skills persistence and isolation.
func TestARunsMessageIsAdmittedWithItsSettings(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	driver := rig.a.Drives(nil)
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "Describe it.",
		Instructions: "Answer in French.", Skills: []string{"notes"}}})
	if err != nil || reply.Text != "ok" {
		t.Fatalf("drive result = %+v, %v", reply, err)
	}
	if !strings.Contains(rig.wire.lastSystem(), "Answer in French.") {
		t.Errorf("system prompt = %q, want French instructions", rig.wire.lastSystem())
	}
	rows := rig.rows(t)
	row := saying(rows, "Describe it.")
	if row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCompleted || row.Attempts != 1 ||
		row.Principal != rig.local() {
		t.Fatalf("run row = %s", described(rows))
	}
	asked, _ := row.Payload.Value("settings").(*jsonx.Object)
	listed, _ := row.Payload.Value("skills").([]any)
	if asked.Value(agentconfig.ChatInstructions) != "Answer in French." || !slices.Equal(listed, []any{"notes"}) {
		t.Errorf("run payload = %v", row.Payload)
	}
	if reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "Plain run."}}); err != nil ||
		reply.Text != "ok" {
		t.Fatalf("plain run = %+v, %v", reply, err)
	}
	rows = rig.rows(t)
	if row := saying(rows, "Plain run."); row == nil || row.Outcome != authority.OutcomeCompleted || row.Payload.Value("settings") != nil {
		t.Errorf("plain run row = %s", described(rows))
	}
}

// TestLedgerRefusalsAreSaidInTheirOwnWords verifies refusal mapping, error chain preservation, and claim blocking classification.
func TestLedgerRefusalsAreSaidInTheirOwnWords(t *testing.T) {
	for reason, want := range map[string]error{fault.ReasonQueueFull: errQueueFull(), fault.ReasonSessionBusy: errSessionBusy(),
		fault.ReasonUnknownExecution: errCutOff()} {
		refusal := fault.Refuse(reason, "session_id", "ledger detail")
		if got := refusalOf(refusal); got != want {
			t.Errorf("refusalOf(%s) = %q, want %q", reason, got, want)
		}
		if got := refusalOf(fmt.Errorf("claiming: %w", refusal)); got != want {
			t.Errorf("refusalOf(wrapped %s) = %q, want %q", reason, got, want)
		}
	}
	if got := refusalOf(&fault.UnknownExecution{Entity: "session", ID: "s1", Field: "session_id"}); got != errCutOff() {
		t.Errorf("refusalOf(UnknownExecution) = %q, want errCutOff", got)
	}
	other := fault.Refuse(fault.ReasonNotFound, "session_id", "session not found")
	plain := errors.New("The disk is full.")
	if refusalOf(other) != error(other) || refusalOf(plain) != plain {
		t.Error("refusalOf unexpectedly modified unmapped error")
	}
	if !strings.Contains(errQueueFull().Error(), fmt.Sprint(authority.QueueMax)) {
		t.Errorf("errQueueFull = %q, missing queue max", errQueueFull())
	}
	rig := ledgered(t, false)
	r := rig.run(t)
	said := rig.a.turnRefusal(t.Context(), r, fault.Refuse(fault.ReasonQueueFull, "session_id", "full"))
	if said.Error() != errQueueFull().Error() {
		t.Errorf("turnRefusal = %q, want %q", said, errQueueFull())
	}
	if refusal, ok := fault.Refused(said); !ok || refusal.Reason != fault.ReasonQueueFull || !refusedFor(said) {
		t.Errorf("turnRefusal lost underlying refusal: %v", refusal)
	}
	if refusedFor(plain) {
		t.Error("refusedFor returned true for non-refusal error")
	}
	// Only interrupted-turn refusals cause queued inputs to wait behind the cut-off turn.
	busy, lost := fault.Refuse(fault.ReasonSessionBusy, "", ""), &fault.UnknownExecution{Entity: "session", ID: "s1"}
	if !blocking(busy) || !blocking(lost) || blocking(said) || cutShort(busy) || !cutShort(lost) {
		t.Error("unexpected claim refusal classification")
	}
	if waitsBehindCut(lost) || !waitsBehindCut(&behindCut{rig.a.turnRefusal(t.Context(), r, lost)}) {
		t.Error("unexpected waitsBehindCut result")
	}
}

// TestAFullQueueIsToldToItsSender verifies queue-full refusals across window, chat, and command inputs.
func TestAFullQueueIsToldToItsSender(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	chat, err := rig.a.Chats().Follow(ctx, rig.id, true)
	if err != nil {
		t.Fatal(err)
	}
	// The queue is filled with inputs from another principal.
	for i := range authority.QueueMax {
		rig.admit(t, authority.PrincipalLocal.With("filler"), map[string]any{"text": fmt.Sprintf("filler %d", i)})
	}
	full := errQueueFull().Error()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "one too many\nand a second line", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, answeredText("one too many", full))
	if err := rig.a.Chats().Send(ctx, rig.id, gateway.Said{Text: "and from the chat", ID: "c2", Platform: "Telegram"}); err != nil {
		t.Fatal(err)
	}
	for told := false; !told; {
		select {
		case event, ok := <-chat:
			if !ok {
				t.Fatal("chat stream closed unexpectedly")
			}
			told = strings.Contains(event.Notice, "and from the chat") && strings.Contains(event.Notice, full)
		case <-time.After(within):
			t.Fatal("timed out waiting for chat refusal notice")
		}
	}
	if queued := queuedTexts(r); len(queued) != 0 {
		t.Errorf("refused messages remained in queue: %q", queued)
	}
	rows := rig.rows(t)
	if len(rows) != authority.QueueMax || saying(rows, "one too many\nand a second line") != nil || saying(rows, "and from the chat") != nil {
		t.Errorf("unexpected ledger rows: %s", described(rows))
	}
	if _, err := rig.a.QueueMessage(ctx, rig.id, "queued by command"); err != nil {
		t.Fatal(err)
	}
	heard(t, events, full)
	if rig.wire.count() != 0 || saying(rig.rows(t), "queued by command") != nil {
		t.Errorf("refused input reached provider %d times or ledger: %s", rig.wire.count(), described(rig.rows(t)))
	}
}

// TestMessagesWaitBehindATurnCutShort verifies that queued inputs wait behind an interrupted turn until /discard resolves it.
func TestMessagesWaitBehindATurnCutShort(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	release := rig.wire.hold()
	defer release()
	first := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "the first ask", surface: "tui", turn: first}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	if err := rig.a.wrote(ctx, rig.id, writing{text: "waits its turn", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	// Marking the running turn unknown simulates a failed settlement.
	r.mu.Lock()
	c := r.claimed
	r.mu.Unlock()
	if c == nil {
		t.Fatal("missing claim on active turn")
	}
	if _, err := rig.store.Ledger().MarkUnknown(ctx, c.fence, c.admission, nil); err != nil {
		t.Fatal(err)
	}
	release()
	turnOver(t, first)
	cutWords := errCutOff().Error()
	heard(t, events, cutWords)
	rows := rig.rows(t)
	if lost := saying(rows, "the first ask"); lost == nil || lost.Status != authority.AdmissionUnknown {
		t.Fatalf("first turn row = %s", described(rows))
	}
	if waiting := saying(rows, "waits its turn"); waiting == nil || waiting.Status != authority.AdmissionQueued || waiting.Attempts != 0 {
		t.Fatalf("waiting row = %s", described(rows))
	}
	if queued := queuedTexts(r); !slices.Equal(queued, []string{"waits its turn"}) || rig.wire.count() != 1 {
		t.Fatalf("queue = %q after %d requests", queued, rig.wire.count())
	}
	if err := rig.a.wrote(ctx, rig.id, writing{text: "not now", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, answeredText("not now", cutWords))
	job := &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "from a run"}}
	if _, err := rig.a.Drives(nil).Drive(ctx, job); !errors.Is(err, errCutOff()) {
		t.Errorf("drive error = %v, want errCutOff", err)
	}
	if rows := rig.rows(t); saying(rows, "not now") != nil || saying(rows, "from a run") != nil {
		t.Errorf("refused messages reached ledger: %s", described(rows))
	}
	discarded, err := sessionsserver.DiscardTurns(ctx, rig.store, rig.id, nil)
	if err != nil || len(discarded) != 1 || discarded[0] != c.admission {
		t.Fatalf("discard = %v, %v", discarded, err)
	}
	if asked := rig.wire.next(t); !strings.Contains(asked, "waits its turn") {
		t.Errorf("post-discard request = %q", asked)
	}
	rows = rig.until(t, "waiting message settled", settled("waits its turn", authority.OutcomeCompleted))
	if waiting := saying(rows, "waits its turn"); waiting.Attempts != 1 {
		t.Errorf("waiting row = %s", described(rows))
	}
	if lost := saying(rows, "the first ask"); lost.Status != authority.AdmissionTerminal || lost.Outcome != authority.OutcomeInterrupted {
		t.Errorf("discarded row = %s", described(rows))
	}
	r.mu.Lock()
	awaiting := r.awaiting
	r.mu.Unlock()
	if awaiting {
		t.Error("run still awaiting after interrupted turn resolved")
	}
}

// TestContinueReclaimsTheFirstTurnCutShort verifies /continue reclaims an interrupted turn, appends the resume note, and settles it.
func TestContinueReclaimsTheFirstTurnCutShort(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	events := watching(t, rig.run(t))
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "This session has no interrupted reply to resume." {
		t.Fatalf("Continue with no interrupted turn = %q, %v", note, err)
	}
	lost := rig.cut(t, map[string]any{"text": "finish the report"})
	release := rig.wire.hold()
	defer release()
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
		t.Fatalf("Continue = %q, %v", note, err)
	}
	if asked := rig.wire.next(t); !strings.Contains(asked, resumedNote) {
		t.Errorf("resumed request = %q, missing resumedNote", asked)
	}
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "The interrupted reply is already resuming." {
		t.Errorf("Continue while resuming = %q, %v", note, err)
	}
	release()
	rows := rig.until(t, "resumed turn settled", settled("finish the report", authority.OutcomeCompleted))
	row := saying(rows, "finish the report")
	if row.ID != lost.ID || row.Attempts != 2 || row.Generation <= lost.Generation {
		t.Errorf("resumed row = %s, after %d attempts at generation %d", described(rows), lost.Attempts, lost.Generation)
	}
	result, err := rig.store.Ledger().SettledResult(ctx, row.ID, nil)
	if err != nil || result == nil {
		t.Fatalf("missing resumed settled result: %v", err)
	}
	if inner, _ := result.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "ok" {
		t.Errorf("resumed result = %v", result.Result)
	}
	shown, err := rig.store.Messages(ctx, rig.id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shown, func(m *sessionsv1.Message) bool {
		return m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetText() == resumedNote && m.GetDisplay() == "auto_continue"
	}) {
		t.Error("transcript missing resumedNote auto_continue message")
	}
	// After settlement, no interrupted turn remains to resume.
	quiet(t, events)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "This session has no interrupted reply to resume." {
		t.Errorf("Continue after settle = %q, %v", note, err)
	}
}

// TestServeTakesUpTurnsCutShort verifies startup recovery of interrupted turns and auto-continue attempt limits.
func TestServeTakesUpTurnsCutShort(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(map[bool]string{true: "fresh", false: "attempt limit reached"}[fresh], func(t *testing.T) {
			rig := ledgered(t, false)
			ctx := t.Context()
			if !fresh {
				if err := rig.cfg.In("default").Set(sessionsconfig.AutoContinueAttempts, 1); err != nil {
					t.Fatal(err)
				}
			}
			payload := payloadOf("write it down", &wants{settings: map[string]any{agentconfig.ChatInstructions: "Answer in verse."},
				skills: []string{"notes"}}, byline{})
			c := rig.claimWith(t, payload)
			// Simulate process restart by beginning a new epoch.
			if _, err := rig.store.Epochs().BeginEpoch(ctx, epochInstance); err != nil {
				t.Fatal(err)
			}
			if lost := rig.row(t, c.admission); lost.Status != authority.AdmissionUnknown {
				t.Fatalf("prior turn status = %s, want unknown", lost.Status)
			}
			rig.a.serve(ctx)
			r := rig.a.here(rig.id)
			if r == nil {
				t.Fatal("session with interrupted turn was not recovered")
			}
			if !fresh {
				if row := rig.row(t, c.admission); row.Status != authority.AdmissionUnknown || rig.wire.count() != 0 {
					t.Fatalf("exhausted turn auto-resumed: %s after %d requests", row.Status, rig.wire.count())
				}
				if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
					t.Fatalf("Continue = %q, %v", note, err)
				}
			}
			rows := rig.until(t, "interrupted turn settled", settled("write it down", authority.OutcomeCompleted))
			if row := saying(rows, "write it down"); row.ID != c.admission || row.Attempts != 2 {
				t.Errorf("recovered row = %s", described(rows))
			}
			if !strings.Contains(rig.wire.lastSystem(), "Answer in verse.") {
				t.Errorf("resumed system prompt = %q", rig.wire.lastSystem())
			}
			tk := newTicket()
			if err := rig.a.wrote(ctx, rig.id, writing{text: "and then", surface: "tui", turn: tk}); err != nil {
				t.Fatal(err)
			}
			turnOver(t, tk)
			if strings.Contains(rig.wire.lastSystem(), "Answer in verse.") {
				t.Errorf("per-run instructions leaked to next turn: %q", rig.wire.lastSystem())
			}
		})
	}
}

// TestATurnCutShortAfterItsAnswerIsNeverRunAgain verifies that interrupted turns with a completed assistant reply settle without re-running.
func TestATurnCutShortAfterItsAnswerIsNeverRunAgain(t *testing.T) {
	// cut claims a turn, writes ending messages, marks it unknown, and invokes pickUp.
	cut := func(t *testing.T, rig *ledgerRig, routed bool, ending ...*sessionsv1.Message) *turnClaim {
		t.Helper()
		ctx := t.Context()
		r := rig.run(t)
		if routed {
			if err := rig.store.SetRoute(ctx, "testapp", "agent:main:testapp:dm:1", `{"session_id":"`+rig.id+`"}`); err != nil {
				t.Fatal(err)
			}
		}
		c := rig.claimWith(t, payloadOf("write it down", nil, byline{}))
		if len(ending) > 0 {
			if err := rig.store.Append(ctx, rig.id, ending...); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := rig.store.Ledger().MarkUnknown(ctx, c.fence, c.admission, nil); err != nil {
			t.Fatalf("MarkUnknown failed: %v", err)
		}
		if lost := rig.row(t, c.admission); lost.Status != authority.AdmissionUnknown {
			t.Fatalf("status = %s, want unknown", lost.Status)
		}
		rig.a.pickUp(ctx, rig.store, r)
		return c
	}
	asked := func() *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "write it down"}
	}
	answer := func() *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Written down."}
	}
	// The transcript must still end with the answer without running a resumed turn.
	untouched := func(t *testing.T, rig *ledgerRig) {
		t.Helper()
		messages, err := rig.store.Messages(t.Context(), rig.id, sessions.Model)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(messages); n == 0 || messages[n-1].GetText() != "Written down." || rig.wire.count() != 0 {
			t.Fatalf("answered turn re-ran: %d requests, transcript = %v", rig.wire.count(), messages)
		}
	}
	t.Run("no chat app", func(t *testing.T) {
		rig := ledgered(t, false)
		c := cut(t, rig, false, asked(), answer())
		untouched(t, rig)
		if row := rig.row(t, c.admission); row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeInterrupted ||
			row.Attempts != 1 {
			t.Fatalf("answered turn status = %s %s after %d attempts", row.Status, row.Outcome, row.Attempts)
		}
	})
	t.Run("a chat app route", func(t *testing.T) {
		rig := ledgered(t, false)
		c := cut(t, rig, true, asked(), answer())
		untouched(t, rig)
		if row := rig.row(t, c.admission); row.Status != authority.AdmissionUnknown || row.Attempts != 1 {
			t.Fatalf("routed answered turn status = %s after %d attempts", row.Status, row.Attempts)
		}
	})
	t.Run("ends with the user's message", func(t *testing.T) {
		rig := ledgered(t, false)
		c := cut(t, rig, false, asked())
		rows := rig.until(t, "interrupted turn settled", settled("write it down", authority.OutcomeCompleted))
		if row := saying(rows, "write it down"); row.ID != c.admission || row.Attempts != 2 || rig.wire.count() == 0 {
			t.Fatalf("unanswered turn row = %s after %d requests", described(rows), rig.wire.count())
		}
	})
	t.Run("an answer from before the turn", func(t *testing.T) {
		rig := ledgered(t, false)
		earlier := answer()
		earlier.Time = timestamppb.New(time.Now().Add(-time.Hour))
		c := cut(t, rig, false, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "an earlier ask",
			Time: timestamppb.New(time.Now().Add(-2 * time.Hour))}, earlier)
		rows := rig.until(t, "interrupted turn settled", settled("write it down", authority.OutcomeCompleted))
		if row := saying(rows, "write it down"); row.ID != c.admission || row.Attempts != 2 || rig.wire.count() == 0 {
			t.Fatalf("pre-turn answer row = %s after %d requests", described(rows), rig.wire.count())
		}
	})
}

// TestQueuedInputsComeBackAfterARestart verifies requeueing of pending inputs after restart, holding stale ones until released.
func TestQueuedInputsComeBackAfterARestart(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(map[bool]string{true: "fresh", false: "held"}[fresh], func(t *testing.T) {
			rig := ledgered(t, false)
			ctx := t.Context()
			if !fresh {
				if err := rig.cfg.In("default").Set(sessionsconfig.AutoContinueEnabled, false); err != nil {
					t.Fatal(err)
				}
			}
			waiting := rig.admit(t, rig.local(), map[string]any{"text": "sent before the restart"})
			r := rig.run(t)
			if !fresh {
				r.mu.Lock()
				held, queued := r.held, len(r.queue)
				r.mu.Unlock()
				if held != heldStopped || queued != 1 || rig.wire.count() != 0 {
					t.Fatalf("held = %q, queued = %d, requests = %d", held, queued, rig.wire.count())
				}
				if note, err := rig.a.ReleaseQueue(ctx, rig.id); err != nil || note != "Sending 1 held message now." {
					t.Fatalf("ReleaseQueue = %q, %v", note, err)
				}
			}
			rows := rig.until(t, "pre-restart message settled", settled("sent before the restart", authority.OutcomeCompleted))
			if row := saying(rows, "sent before the restart"); row.ID != waiting.ID || row.Attempts != 1 || len(rows) != 1 {
				t.Errorf("pre-restart row = %s", described(rows))
			}
		})
	}
}

// TestWithdrawnMessagesAreCancelled verifies that removing or editing queued messages cancels their admission rows.
func TestWithdrawnMessagesAreCancelled(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	release := rig.wire.hold()
	defer release()
	first := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "the running ask", surface: "tui", turn: first}); err != nil {
		t.Fatal(err)
	}
	rig.wire.next(t)
	for _, text := range []string{"take me out", "keep me", "change me"} {
		if err := rig.a.wrote(ctx, rig.id, writing{text: text, surface: "tui"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rig.a.RemoveQueued(ctx, rig.id, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.a.EditQueued(ctx, rig.id, 2, "changed"); err != nil {
		t.Fatal(err)
	}
	if err := r.ledger.settled(ctx); err != nil {
		t.Fatal(err)
	}
	rows := rig.rows(t)
	for text, want := range map[string]authority.AdmissionStatus{
		"take me out": authority.AdmissionTerminal,
		"change me":   authority.AdmissionTerminal,
		"keep me":     authority.AdmissionQueued,
		"changed":     authority.AdmissionQueued,
	} {
		row := saying(rows, text)
		if row == nil || row.Status != want || want == authority.AdmissionTerminal && row.Outcome != authority.OutcomeCancelled {
			t.Fatalf("%q row = %s", text, described(rows))
		}
	}
	if len(rows) != 5 {
		t.Fatalf("unexpected row count: %s", described(rows))
	}
	release()
	rows = rig.until(t, "remaining queued messages settled", func(rows []authority.Admission) bool {
		return settled("keep me", authority.OutcomeCompleted)(rows) && settled("changed", authority.OutcomeCompleted)(rows)
	})
	if row := saying(rows, "take me out"); row.Outcome != authority.OutcomeCancelled || row.Attempts != 0 {
		t.Errorf("removed row = %s", described(rows))
	}
}

// TestATurnTakenAgainThatNoTurnRunsIsCutShortAgain verifies that reclaimed turns revert to unknown if the run closes or shuts down before executing.
func TestATurnTakenAgainThatNoTurnRunsIsCutShortAgain(t *testing.T) {
	t.Run("released", func(t *testing.T) {
		rig := ledgered(t, false)
		ctx := t.Context()
		r := rig.run(t)
		lost := rig.cut(t, map[string]any{"text": "pick me up"})
		open, err := rig.a.life.gates.enter(ctx, rig.id)
		if err != nil {
			t.Fatal(err)
		}
		release := sync.OnceFunc(open)
		defer release()
		// Run an internal notice turn while the interrupted turn is reclaimed behind it.
		if err := rig.a.deliver(r, tools.Notice{Text: "The background job finished."}, tools.Author{}); err != nil {
			t.Fatal(err)
		}
		if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
			t.Fatalf("Continue = %q, %v", note, err)
		}
		if row := rig.row(t, lost.ID); row.Status != authority.AdmissionStarted || row.Attempts != 2 {
			t.Fatalf("reclaimed status = %s after %d attempts", row.Status, row.Attempts)
		}
		rig.a.close(r, "")
		rows := rig.until(t, "reclaimed turn reverted to unknown", func(rows []authority.Admission) bool {
			row := saying(rows, "pick me up")
			return row != nil && row.Status == authority.AdmissionUnknown
		})
		release()
		if row := saying(rows, "pick me up"); row.Attempts != 2 {
			t.Errorf("reverted row = %s", described(rows))
		}
		r.mu.Lock()
		again, reclaimed := r.again, r.reclaimed
		r.mu.Unlock()
		if again || reclaimed != nil {
			t.Error("released run still retains reclaimed turn")
		}
	})
	t.Run("icebath closing", func(t *testing.T) {
		rig := ledgered(t, false)
		ctx := t.Context()
		r := rig.run(t)
		lost := rig.cut(t, map[string]any{"text": "pick me up"})
		rig.a.cancel()
		if err := rig.a.resume(ctx, rig.store, r, lost); err == nil {
			t.Fatal("resume succeeded during shutdown")
		}
		if row := rig.row(t, lost.ID); row.Status != authority.AdmissionUnknown || row.Attempts != 2 {
			t.Errorf("shutdown status = %s after %d attempts", row.Status, row.Attempts)
		}
		r.mu.Lock()
		again, reclaimed, resuming := r.again, r.reclaimed, r.life.resuming
		r.mu.Unlock()
		if again || reclaimed != nil || resuming != "" {
			t.Error("run still retains reclaimed turn after shutdown failure")
		}
	})
}

// TestLedgerRefusalsSpeakTheSessionLanguage verifies localized refusal messages and error chains using the German catalog.
func TestLedgerRefusalsSpeakTheSessionLanguage(t *testing.T) {
	settings := config.New(t.TempDir())
	t.Cleanup(func() { settings.Close() })
	german := languages.New(settings).Language(settings, "de")
	// The helper returns the German translation and fails if missing.
	words := func(text lang.Text) string {
		t.Helper()
		said := german.Say(text)
		if said == text.String() {
			t.Errorf("missing German translation for %q", text.String())
		}
		return said
	}
	for _, refusal := range []error{errCutOff(), errQueueFull(), errSessionBusy()} {
		if german.Error(refusal) == refusal.Error() {
			t.Errorf("missing German translation for %q", refusal)
		}
	}
	full := german.Error(errQueueFull())
	if !strings.Contains(full, fmt.Sprintf("%d Nachrichten", authority.QueueMax)) {
		t.Errorf("German queue-full message = %q", full)
	}
	if notice := german.Copy(refusedNoticeName, refusedNotice); notice == refusedNotice {
		t.Errorf("missing German translation for notice %q", refusedNoticeName)
	}
	rig := ledgered(t, true)
	rig.a.Speaking(func(*config.Config, ...string) *lang.Language { return german })
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != words(lang.T("This session has no interrupted reply to resume.")) {
		t.Fatalf("Continue with no interrupted turn = %q, %v", note, err)
	}
	rig.cut(t, map[string]any{"text": "finish the report"})
	cutWords := german.Error(errCutOff())
	if err := rig.a.wrote(ctx, rig.id, writing{text: "meanwhile", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, answeredText("meanwhile", cutWords))
	job := &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "from a run"}}
	if _, err := rig.a.Drives(nil).Drive(ctx, job); !errors.Is(err, errCutOff()) || err.Error() != cutWords {
		t.Errorf("drive error = %v, want %q", err, cutWords)
	}
	if _, err := rig.a.QueueMessage(ctx, rig.id, "queued behind the cut"); !errors.Is(err, errCutOff()) || err.Error() != cutWords {
		t.Errorf("QueueMessage error = %v, want %q", err, cutWords)
	}
	rig.faults.failing(nil, fault.Refuse(fault.ReasonSessionBusy, "session_id", "another conversation turn is running"))
	_, err := rig.a.Continue(ctx, rig.id)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonSessionBusy {
		t.Errorf("Continue refusal lost underlying ReasonSessionBusy: %v", err)
	}
	// Format the /continue refusal error in the session language.
	if said := german.Error(err); said == err.Error() || strings.Contains(said, "Couldn't") ||
		!strings.HasSuffix(said, german.Error(errSessionBusy())) {
		t.Errorf("German Continue error = %q", said)
	}
	rig.faults.failing(nil, nil)
	release := rig.wire.hold()
	defer release()
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != words(lang.T("Resuming the interrupted reply.")) {
		t.Fatalf("Continue = %q, %v", note, err)
	}
	rig.wire.next(t)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != words(lang.T("The interrupted reply is already resuming.")) {
		t.Errorf("Continue while resuming = %q, %v", note, err)
	}
	release()
	rig.until(t, "resumed turn settled", settled("finish the report", authority.OutcomeCompleted))
	quiet(t, events)
	for i := range authority.QueueMax {
		rig.admit(t, authority.PrincipalLocal.With("filler"), map[string]any{"text": fmt.Sprintf("filler %d", i)})
	}
	if err := rig.a.wrote(ctx, rig.id, writing{text: "one too many", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, answeredText("one too many", full))
	if _, err := rig.a.QueueMessage(ctx, rig.id, "queued past the cap"); err != nil {
		t.Fatal(err)
	}
	heard(t, events, full)
}
