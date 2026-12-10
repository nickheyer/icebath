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

	"github.com/nickheyer/icebath/v2/internal/approvals"
	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/gateway"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/languages"
	"github.com/nickheyer/icebath/v2/internal/models"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	sqliteconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/nickheyer/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/nickheyer/icebath/v2/internal/projects"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	runs "github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsconfig "github.com/nickheyer/icebath/v2/internal/sessions/config"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsserver "github.com/nickheyer/icebath/v2/internal/sessions/server"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/internal/transport"
	"github.com/nickheyer/icebath/v2/internal/web"
	"github.com/nickheyer/icebath/v2/internal/worktrees"
	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/jsonx"
	"github.com/nickheyer/icebath/v2/pkg/lang"
)

// within bounds every wait of these tests, so a turn or a notice that never comes fails its test instead of hanging it
const within = 30 * time.Second

// ledgerSpecs declares the provider acme for the agents of these tests
type ledgerSpecs struct{}

func (ledgerSpecs) Specs() []provider.Spec {
	return []provider.Spec{{Name: "acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions, Auth: provider.AuthAPIKey}}
}

// scripted is a wire whose answers the test scripts. Each request of a session is told on arrived, with the last text the user wrote in
// it, and kept with the system prompt it carried. It waits while gate holds it, and then fails with failure, refuses as the provider's
// safety filter when refuse is set, or answers with reply. A request whose turn stops while it waits ends with the stop. A title request
// is answered at once
type scripted struct {
	mu      sync.Mutex
	gate    chan struct{}
	reply   string
	failure error
	refuse  bool
	asked   []string
	systems []string
	arrived chan string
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

// hold has the requests of sessions wait from now on, until the function it returns lets them go and the requests after them through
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

// answer sets how the requests from now on end: with a failure when failure is set, refused by the safety filter when refuse is set, and
// otherwise with the reply
func (w *scripted) answer(reply string, failure error, refuse bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reply, w.failure, w.refuse = reply, failure, refuse
}

// next waits for the next request of a session and returns the last text the user wrote in it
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

// count returns how many requests of sessions reached the provider
func (w *scripted) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.asked)
}

// lastSystem returns the system prompt the last request of a session carried
func (w *scripted) lastSystem() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.systems) == 0 {
		return ""
	}
	return w.systems[len(w.systems)-1]
}

// faulty stands in for the SQLite store of a test, with the store's admission ledger behind a faultyLedger
type faulty struct {
	sessions.Store
	ledger *faultyLedger
}

func (f *faulty) Stores() map[string]sessions.Store { return map[string]sessions.Store{"sqlite": f} }

func (f *faulty) Ledger() authority.Admissions { return f.ledger }

func (f *faulty) Workers() workers.Executions {
	return faultyWorkers{Executions: f.Store.Workers(), ledger: f.ledger}
}

// faultyWorkers is the execution ledger of a faulty store, whose claims of turns take the refusals of its faultyLedger and count among its
// claims. It keeps the kind of every turn started on it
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

// faultyLedger is the admission ledger of a store that fails Settle with settle and Reclaim with reclaim while they are set, and refuses
// the next refusals claims as work of the conversation cut short does, a claim of a turn among them. It counts the claims asked of it
type faultyLedger struct {
	authority.Admissions
	mu       sync.Mutex
	settle   error
	reclaim  error
	refusals int
	claims   int
	// The kinds of the executions the turns started on the store ran as, in order
	kinds []workers.Kind
}

// started keeps the kind of an execution a turn started as
func (l *faultyLedger) started(kind workers.Kind) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kinds = append(l.kinds, kind)
}

// startedKinds returns the kinds of the executions the turns started as, in order
func (l *faultyLedger) startedKinds() []workers.Kind {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.kinds)
}

// failing sets the failures of Settle and Reclaim, nil for none
func (l *faultyLedger) failing(settle, reclaim error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.settle, l.reclaim = settle, reclaim
}

// refuse has the next claims refused, as many as given
func (l *faultyLedger) refuse(claims int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.refusals = claims
}

// claimed returns how many claims were asked of the ledger
func (l *faultyLedger) claimed() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.claims
}

// claiming counts a claim of the session, and returns the refusal of work cut short while refusals are left to give
func (l *faultyLedger) claiming(session string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.claims++
	if l.refusals == 0 {
		return nil
	}
	l.refusals--
	return &fault.UnknownExecution{Entity: "session", ID: session, Field: "session_id",
		Detail: "work of the conversation was cut short and waits to be resolved"}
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

// ledgerRig is an agent over a SQLite store of the test's own, the profile default on the provider acme with the scripted wire, and a
// session that a window made. Messages sent while a reply runs wait their turn
type ledgerRig struct {
	a     *Agent
	cfg   *config.Config
	store sessions.Store
	wire  *scripted
	id    string
	// shut closes the agent once, in the test or as it ends
	shut func()
	// faults fails the ledger verbs a test names. nil for a rig whose store answers as it is
	faults *faultyLedger
}

// ledgered returns a rig, its store's admission ledger behind a faultyLedger when faults is set
func ledgered(t *testing.T, faults bool) *ledgerRig {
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
	// The provider's default model, which a session that names no model takes, and a known window, so no reply asks acme.test for it
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "a1"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(modelsconfig.Overrides, map[string]any{"acme": map[string]any{modelsconfig.EveryModel: map[string]any{
		modelsconfig.OverrideContext: 128000}}}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{agentconfig.BusyInputMode, agentconfig.BusyChatMode} {
		if err := settings.Set(mode, agentconfig.BusyQueue); err != nil {
			t.Fatal(err)
		}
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

// run returns the agent's run for the rig's session, which takes the session for this process
func (g *ledgerRig) run(t *testing.T) *run {
	t.Helper()
	r, err := g.a.run(g.id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// local returns the principal of a window or a command client of this process
func (g *ledgerRig) local() authority.Principal {
	return authority.PrincipalLocal.With(g.a.sessions.Key())
}

// admit admits an input with the payload to the session for the principal under the epoch of this process, as the entrance of another
// sender does, and returns its row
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
		t.Fatalf("the input %v was not admitted: %v", payload, err)
	}
	return row
}

// claim admits an input with the text for a window of this process and claims it as the turn of the session, and returns the claim a
// turn settles
func (g *ledgerRig) claim(t *testing.T, text string) *turnClaim {
	t.Helper()
	return g.claimWith(t, map[string]any{"text": text})
}

// cut admits an input with the payload for a window of this process, claims it and marks it unknown, as a turn whose settlement failed,
// and returns its row
func (g *ledgerRig) cut(t *testing.T, payload map[string]any) authority.Admission {
	t.Helper()
	text, _ := payload["text"].(string)
	c := g.claimWith(t, payload)
	if _, err := g.store.Ledger().MarkUnknown(t.Context(), c.fence, c.admission, nil); err != nil {
		t.Fatalf("the turn of %q was not cut short: %v", text, err)
	}
	return g.row(t, c.admission)
}

// claimWith admits an input with the payload for a window of this process and claims it, and returns the claim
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
		t.Fatalf("the input %v was not claimed: %v", payload, err)
	}
	return &turnClaim{key: keyOf(row), admission: row.ID, fence: claimed.Fence(), mark: claimed.TranscriptMark, seq: claimed.Seq}
}

// row returns the ledger row with the id
func (g *ledgerRig) row(t *testing.T, id string) authority.Admission {
	t.Helper()
	found, err := g.store.Ledger().Get(t.Context(), id)
	if err != nil || found == nil {
		t.Fatalf("the ledger has no row %s: %v", id, err)
	}
	return *found
}

// rows returns every ledger row of the session, in their order
func (g *ledgerRig) rows(t *testing.T) []authority.Admission {
	t.Helper()
	rows, err := g.store.Ledger().List(t.Context(), g.id, false)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// until reads the ledger rows of the session each time the store tells a change, until done holds for them, and returns them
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
			t.Fatalf("the ledger never showed %s: %s", what, described(rows))
		}
	}
}

// settled reports whether the row with the text is terminal with the outcome
func settled(text string, outcome authority.AdmissionOutcome) func(rows []authority.Admission) bool {
	return func(rows []authority.Admission) bool {
		row := saying(rows, text)
		return row != nil && row.Status == authority.AdmissionTerminal && row.Outcome == outcome
	}
}

// saying returns the row whose input has the text, nil for none
func saying(rows []authority.Admission, text string) *authority.Admission {
	at := slices.IndexFunc(rows, func(row authority.Admission) bool { return textIn(row.Payload) == text })
	if at < 0 {
		return nil
	}
	return &rows[at]
}

// described says the rows as a failure lists them
func described(rows []authority.Admission) string {
	var out []string
	for _, row := range rows {
		out = append(out, fmt.Sprintf("%q %s %s attempts %d by %s", textIn(row.Payload), row.Status, row.Outcome, row.Attempts, row.Principal))
	}
	return "[" + strings.Join(out, "; ") + "]"
}

// watching follows what the run publishes, as a run of the host does, until the test ends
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

// heard waits for the notice the run publishes with exactly the text
func heard(t *testing.T, events <-chan *agentv1.WatchResponse, text string) {
	t.Helper()
	deadline := time.After(within)
	var told []string
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("the run stopped publishing before it said %q, after %q", text, told)
			}
			if notice := event.GetNotice(); notice != "" {
				if notice == text {
					return
				}
				told = append(told, notice)
			}
		case <-deadline:
			t.Fatalf("the run never said %q, only %q", text, told)
		}
	}
}

// quiet waits until the run publishes that it stopped working: its last turn over and nothing left to start
func quiet(t *testing.T, events <-chan *agentv1.WatchResponse) {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("the run stopped publishing before it stopped working")
			}
			if busy, ok := event.GetEvent().(*agentv1.WatchResponse_Busy); ok && !busy.Busy {
				return
			}
		case <-deadline:
			t.Fatal("the run never stopped working")
		}
	}
}

// turnOver waits for the end of the turn the ticket hears about
func turnOver(t *testing.T, tk *ticket) turnEnd {
	t.Helper()
	select {
	case end := <-tk.ended:
		return end
	case <-time.After(within):
		t.Fatal("the turn never ended")
	}
	return turnEnd{}
}

// queuedTexts returns the texts of the messages waiting in the run's queue, in their order
func queuedTexts(r *run) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, q := range r.queue {
		out = append(out, q.text)
	}
	return out
}

// The entrances name who sent an input: a window, an editor or a command client is this process as a local client, a chat app is the
// app, and a message no surface sent keeps the sender the run has, this process until an entrance took a message. The key a run knows
// an input by names its sender and request id, and reads back from its row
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
			t.Errorf("a message from %q (picks %v) is sent by %q, want %q", c.message.surface, c.message.picks, got, c.want)
		}
	}
	r.mu.Lock()
	first := rig.a.principalOf(r)
	r.principal = authority.PrincipalMessaging.With("telegram")
	later := rig.a.principalOf(r)
	r.mu.Unlock()
	if first != local || later != authority.PrincipalMessaging.With("telegram") {
		t.Errorf("the run admits for %q before an entrance named a sender and %q after", first, later)
	}
	key := inputKey(local, "request-1")
	if principal, request, ok := keyed(key); !ok || principal != local || request != "request-1" {
		t.Errorf("the key %q reads as %q, %q, %v", key, principal, request, ok)
	}
	if keyOf(authority.Admission{Principal: local, Request: "request-1"}) != key {
		t.Error("a row's key is not the key its input was admitted under")
	}
	for _, text := range []string{"no separator", "\x00request-1", string(local) + "\x00", ""} {
		if _, _, ok := keyed(text); ok {
			t.Errorf("%q reads as an input key", text)
		}
	}
}

// What a run asks of its message's turn goes into the payload it is admitted with, copied, and comes back from the stored row: its
// settings, its skills, and whether it names a model or a provider of its own. A plain input asks nothing
func TestAdmittedPayloadsKeepWhatARunAsks(t *testing.T) {
	rig := ledgered(t, false)
	if got := payloadOf("plain words", nil, byline{}); len(got) != 1 || got["text"] != "plain words" {
		t.Fatalf("a plain input is admitted with %v", got)
	}
	asked := &wants{settings: map[string]any{agentconfig.ChatInstructions: "Answer in French.", agentconfig.MaxTurns: 3},
		skills: []string{"notes", "trips"}}
	payload := payloadOf("with settings", asked, byline{})
	// The payload holds copies, so a change to the run's request after the admission never reaches the stored input
	asked.settings[agentconfig.ChatInstructions] = "changed"
	asked.skills[0] = "changed"
	stored := rig.row(t, rig.admit(t, rig.local(), payload).ID)
	if textIn(stored.Payload) != "with settings" {
		t.Errorf("the stored input says %q", textIn(stored.Payload))
	}
	back := wantsIn(stored.Payload)
	if back == nil || back.settings[agentconfig.ChatInstructions] != "Answer in French." || back.settings[agentconfig.MaxTurns] != float64(3) ||
		!slices.Equal(back.skills, []string{"notes", "trips"}) || back.routed {
		t.Fatalf("the stored input asks %+v", back)
	}
	routed := rig.row(t, rig.admit(t, rig.local(), payloadOf("with a model", &wants{settings: map[string]any{agentconfig.Model: "model-b"}}, byline{})).ID)
	if back := wantsIn(routed.Payload); back == nil || !back.routed || len(back.skills) != 0 {
		t.Errorf("an input that names its model asks %+v", back)
	}
	plain := rig.row(t, rig.admit(t, rig.local(), payloadOf("plain words", nil, byline{})).ID)
	if back := wantsIn(plain.Payload); back != nil {
		t.Errorf("a plain input asks %+v", back)
	}
	if textIn(nil) != "" {
		t.Error("a missing payload has a text")
	}
}

// Every input is admitted for its sender, and its turn claims its row and settles it completed with its reply before whatever waits for
// the turn hears that it ended: a message from a window for this process, one from a chat app for the app, and one no entrance names,
// such as a queued command's, for the sender of the last message an entrance took
func TestInputsAreAdmittedForTheirSender(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	tk := newTicket()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "from the window", surface: "tui", turn: tk}); err != nil {
		t.Fatal(err)
	}
	if end := turnOver(t, tk); end.err != nil || end.reply != "ok" {
		t.Fatalf("the window's turn ended with %q, %v", end.reply, end.err)
	}
	// The settlement is written before the turn's end is told
	window := saying(rig.rows(t), "from the window")
	if window == nil || window.Principal != rig.local() || window.Status != authority.AdmissionTerminal ||
		window.Outcome != authority.OutcomeCompleted || window.Attempts != 1 || window.Generation < 1 {
		t.Fatalf("the window's message left %s", described(rig.rows(t)))
	}
	result, err := rig.store.Ledger().SettledResult(ctx, window.ID, nil)
	if err != nil || result == nil {
		t.Fatalf("the window's turn kept no result: %v", err)
	}
	if inner, _ := result.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "ok" {
		t.Errorf("the window's turn kept %v", result.Result)
	}
	r.mu.Lock()
	running := r.claimed
	r.mu.Unlock()
	if running != nil {
		t.Errorf("the run still holds the claim of %s", running.admission)
	}
	chat := authority.PrincipalMessaging.With("telegram")
	if err := rig.a.Chats().Send(ctx, rig.id, gateway.Said{Text: "from the chat", ID: "c1", Platform: "Telegram"}); err != nil {
		t.Fatal(err)
	}
	rows := rig.until(t, "the chat's message settled", settled("from the chat", authority.OutcomeCompleted))
	if row := saying(rows, "from the chat"); row.Principal != chat || row.Attempts != 1 {
		t.Errorf("the chat's message left %s", described(rows))
	}
	if _, err := rig.a.QueueMessage(ctx, rig.id, "from a command"); err != nil {
		t.Fatal(err)
	}
	rows = rig.until(t, "the command's message settled", settled("from a command", authority.OutcomeCompleted))
	if row := saying(rows, "from a command"); row.Principal != chat {
		t.Errorf("a message no entrance named is admitted for %q, want the last sender %q", row.Principal, chat)
	}
}

// A run's message that asks settings and skills of its turn, in a session it did not make, is admitted as its turn begins with those
// settings and skills in its payload, and its turn claims that row and takes them. A run that asks nothing is admitted as it queues
func TestARunsMessageIsAdmittedWithItsSettings(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	driver := rig.a.Drives(nil)
	reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "Describe it.",
		Instructions: "Answer in French.", Skills: []string{"notes"}}})
	if err != nil || reply.Text != "ok" {
		t.Fatalf("the run ended as %+v, %v", reply, err)
	}
	if !strings.Contains(rig.wire.lastSystem(), "Answer in French.") {
		t.Errorf("the run's turn was sent %q", rig.wire.lastSystem())
	}
	rows := rig.rows(t)
	row := saying(rows, "Describe it.")
	if row == nil || row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeCompleted || row.Attempts != 1 ||
		row.Principal != rig.local() {
		t.Fatalf("the run's message left %s", described(rows))
	}
	asked, _ := row.Payload.Value("settings").(*jsonx.Object)
	listed, _ := row.Payload.Value("skills").([]any)
	if asked.Value(agentconfig.ChatInstructions) != "Answer in French." || !slices.Equal(listed, []any{"notes"}) {
		t.Errorf("the run's message is stored as %v", row.Payload)
	}
	if reply, err := driver.Drive(ctx, &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "Plain run."}}); err != nil ||
		reply.Text != "ok" {
		t.Fatalf("the plain run ended as %+v, %v", reply, err)
	}
	rows = rig.rows(t)
	if row := saying(rows, "Plain run."); row == nil || row.Outcome != authority.OutcomeCompleted || row.Payload.Value("settings") != nil {
		t.Errorf("the plain run's message left %s", described(rows))
	}
}

// The three refusals of the ledger a sender can act on are said in words of their own: a full queue, a busy session and a turn cut short.
// Any other refusal and any failure is said as it is. The words keep the refusal in their chain, so its reason still reads
func TestLedgerRefusalsAreSaidInTheirOwnWords(t *testing.T) {
	for reason, want := range map[string]error{fault.ReasonQueueFull: errQueueFull, fault.ReasonSessionBusy: errSessionBusy,
		fault.ReasonUnknownExecution: errCutOff} {
		refusal := fault.Refuse(reason, "session_id", "the ledger's detail")
		if got := refusalOf(refusal); got != want {
			t.Errorf("%s is said as %q", reason, got)
		}
		if got := refusalOf(fmt.Errorf("claiming: %w", refusal)); got != want {
			t.Errorf("a wrapped %s is said as %q", reason, got)
		}
	}
	if got := refusalOf(&fault.UnknownExecution{Entity: "session", ID: "s1", Field: "session_id"}); got != errCutOff {
		t.Errorf("a turn cut short as the store types it is said as %q", got)
	}
	other := fault.Refuse(fault.ReasonNotFound, "session_id", "no session has this id")
	plain := errors.New("The disk is full.")
	if refusalOf(other) != error(other) || refusalOf(plain) != plain {
		t.Error("a refusal of another reason or a failure is not said as it is")
	}
	if !strings.Contains(errQueueFull.Error(), fmt.Sprint(authority.QueueMax)) {
		t.Errorf("the full queue is said as %q", errQueueFull)
	}
	rig := ledgered(t, false)
	r := rig.run(t)
	said := rig.a.turnRefusal(t.Context(), r, fault.Refuse(fault.ReasonQueueFull, "session_id", "full"))
	if said.Error() != errQueueFull.Error() {
		t.Errorf("a full queue ends its turn with %q", said)
	}
	if refusal, ok := fault.Refused(said); !ok || refusal.Reason != fault.ReasonQueueFull || !refusedFor(said) {
		t.Errorf("the words lost the refusal: %v", refusal)
	}
	if refusedFor(plain) {
		t.Error("a failure reads as a refusal of the ledger")
	}
	// A claim the ledger refuses because work of the conversation was cut short, or because another turn runs, ends its turn before it
	// begins, and only a refusal that waits behind turns cut short keeps its input waiting
	busy, lost := fault.Refuse(fault.ReasonSessionBusy, "", ""), &fault.UnknownExecution{Entity: "session", ID: "s1"}
	if !blocking(busy) || !blocking(lost) || blocking(said) || cutShort(busy) || !cutShort(lost) {
		t.Error("the refusals of a claim are not told apart")
	}
	if waitsBehindCut(lost) || !waitsBehindCut(&behindCut{rig.a.turnRefusal(t.Context(), r, lost)}) {
		t.Error("an input waits behind a refusal that names no turn cut short")
	}
}

// An input past the cap of the session's queue is refused, and its sender is told in the words of a full queue: a window and a chat app
// with their message echoed, and nothing queued or admitted for it. An input admitted in the background, such as a queued command's, ends
// its turn with the same words before anything reaches the provider
func TestAFullQueueIsToldToItsSender(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	chat, err := rig.a.Chats().Follow(ctx, rig.id, true)
	if err != nil {
		t.Fatal(err)
	}
	// The queue fills with inputs another sender left waiting
	for i := range authority.QueueMax {
		rig.admit(t, authority.PrincipalLocal.With("filler"), map[string]any{"text": fmt.Sprintf("filler %d", i)})
	}
	full := errQueueFull.Error()
	if err := rig.a.wrote(ctx, rig.id, writing{text: "one too many\nand a second line", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, echo("one too many")+"\n\n"+refusedMark+full)
	if err := rig.a.Chats().Send(ctx, rig.id, gateway.Said{Text: "and from the chat", ID: "c2", Platform: "Telegram"}); err != nil {
		t.Fatal(err)
	}
	for told := false; !told; {
		select {
		case event, ok := <-chat:
			if !ok {
				t.Fatal("the chat stopped hearing of its session")
			}
			told = strings.Contains(event.Notice, "and from the chat") && strings.Contains(event.Notice, full)
		case <-time.After(within):
			t.Fatal("the chat never heard that its message was refused")
		}
	}
	if queued := queuedTexts(r); len(queued) != 0 {
		t.Errorf("refused messages wait in the queue: %q", queued)
	}
	rows := rig.rows(t)
	if len(rows) != authority.QueueMax || saying(rows, "one too many\nand a second line") != nil || saying(rows, "and from the chat") != nil {
		t.Errorf("the ledger holds %s", described(rows))
	}
	if _, err := rig.a.QueueMessage(ctx, rig.id, "queued by command"); err != nil {
		t.Fatal(err)
	}
	heard(t, events, refusedMark+full)
	if rig.wire.count() != 0 || saying(rig.rows(t), "queued by command") != nil {
		t.Errorf("a refused input reached the provider %d times or the ledger: %s", rig.wire.count(), described(rig.rows(t)))
	}
}

// A message queued behind a turn cut short waits in its place, its sender told why, and so does every message sent while the turn waits
// to be resolved: those are refused in the same words and never reach the ledger, a run's message too. Once /discard resolves the turn,
// the store's change reaches the run, and the message that waited claims its row and settles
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
	// The running turn's settlement fails, as one its process could not write: its row is cut short while the turn runs
	r.mu.Lock()
	c := r.claimed
	r.mu.Unlock()
	if c == nil {
		t.Fatal("the running turn holds no claim")
	}
	if _, err := rig.store.Ledger().MarkUnknown(ctx, c.fence, c.admission, nil); err != nil {
		t.Fatal(err)
	}
	release()
	turnOver(t, first)
	cutWords := errCutOff.Error()
	heard(t, events, refusedMark+cutWords)
	rows := rig.rows(t)
	if lost := saying(rows, "the first ask"); lost == nil || lost.Status != authority.AdmissionUnknown {
		t.Fatalf("the first turn left %s", described(rows))
	}
	if waiting := saying(rows, "waits its turn"); waiting == nil || waiting.Status != authority.AdmissionQueued || waiting.Attempts != 0 {
		t.Fatalf("the waiting message left %s", described(rows))
	}
	if queued := queuedTexts(r); !slices.Equal(queued, []string{"waits its turn"}) || rig.wire.count() != 1 {
		t.Fatalf("the queue holds %q after %d requests", queued, rig.wire.count())
	}
	if err := rig.a.wrote(ctx, rig.id, writing{text: "not now", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, echo("not now")+"\n\n"+refusedMark+cutWords)
	job := &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "from a run"}}
	if _, err := rig.a.Drives(nil).Drive(ctx, job); !errors.Is(err, errCutOff) {
		t.Errorf("a run's message to a session with a turn cut short was answered %v", err)
	}
	if rows := rig.rows(t); saying(rows, "not now") != nil || saying(rows, "from a run") != nil {
		t.Errorf("refused messages reached the ledger: %s", described(rows))
	}
	discarded, err := sessionsserver.DiscardTurns(ctx, rig.store, rig.id, nil)
	if err != nil || len(discarded) != 1 || discarded[0] != c.admission {
		t.Fatalf("the discard ended %v: %v", discarded, err)
	}
	if asked := rig.wire.next(t); !strings.Contains(asked, "waits its turn") {
		t.Errorf("the turn after the discard asked %q", asked)
	}
	rows = rig.until(t, "the waiting message settled", settled("waits its turn", authority.OutcomeCompleted))
	if waiting := saying(rows, "waits its turn"); waiting.Attempts != 1 {
		t.Errorf("the waiting message left %s", described(rows))
	}
	if lost := saying(rows, "the first ask"); lost.Status != authority.AdmissionTerminal || lost.Outcome != authority.OutcomeInterrupted {
		t.Errorf("the discarded turn left %s", described(rows))
	}
	r.mu.Lock()
	awaiting := r.awaiting
	r.mu.Unlock()
	if awaiting {
		t.Error("the run still waits for a turn cut short")
	}
}

// /continue picks up the first turn cut short in the session: the ledger starts it again with one more attempt, the model is told it was
// interrupted, and the turn settles with its reply. While its turn runs /continue says it resumes already, and once it settled there is
// nothing to resume
func TestContinueReclaimsTheFirstTurnCutShort(t *testing.T) {
	rig := ledgered(t, false)
	ctx := t.Context()
	events := watching(t, rig.run(t))
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "This session has no interrupted reply to resume." {
		t.Fatalf("/continue with nothing cut short said %q, %v", note, err)
	}
	lost := rig.cut(t, map[string]any{"text": "finish the report"})
	release := rig.wire.hold()
	defer release()
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
		t.Fatalf("/continue said %q, %v", note, err)
	}
	if asked := rig.wire.next(t); !strings.Contains(asked, resumedNote) {
		t.Errorf("the resumed turn asked %q", asked)
	}
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "The interrupted reply is already resuming." {
		t.Errorf("/continue while the turn resumes said %q, %v", note, err)
	}
	release()
	rows := rig.until(t, "the resumed turn settled", settled("finish the report", authority.OutcomeCompleted))
	row := saying(rows, "finish the report")
	if row.ID != lost.ID || row.Attempts != 2 || row.Generation <= lost.Generation {
		t.Errorf("the resumed turn left %s, after %d attempts at generation %d", described(rows), lost.Attempts, lost.Generation)
	}
	result, err := rig.store.Ledger().SettledResult(ctx, row.ID, nil)
	if err != nil || result == nil {
		t.Fatalf("the resumed turn kept no result: %v", err)
	}
	if inner, _ := result.Result.Value("result").(*jsonx.Object); inner.Value("final_response") != "ok" {
		t.Errorf("the resumed turn kept %v", result.Result)
	}
	shown, err := rig.store.Messages(ctx, rig.id, sessions.All)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(shown, func(m *sessionsv1.Message) bool {
		return m.GetRole() == sessionsv1.Role_ROLE_USER && m.GetText() == resumedNote && m.GetDisplay() == "auto_continue"
	}) {
		t.Error("the transcript does not tell the model the turn was interrupted")
	}
	// Once the run is done with the turn, nothing is resumed any more
	quiet(t, events)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "This session has no interrupted reply to resume." {
		t.Errorf("/continue after the turn settled said %q, %v", note, err)
	}
}

// As icebath starts again it takes over the turns its earlier run left started: a fresh one is picked up at once, with what its run asked
// of it, for that turn alone, and settles. One picked up as often as the settings allow waits for /continue, which picks it up
func TestServeTakesUpTurnsCutShort(t *testing.T) {
	for _, fresh := range []bool{true, false} {
		t.Run(map[bool]string{true: "fresh", false: "picked up too often"}[fresh], func(t *testing.T) {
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
			// The run of the process before ends, and the epoch icebath begins as it starts again takes its turn over
			if _, err := rig.store.Epochs().BeginEpoch(ctx, epochInstance); err != nil {
				t.Fatal(err)
			}
			if lost := rig.row(t, c.admission); lost.Status != authority.AdmissionUnknown {
				t.Fatalf("the earlier run's turn is %s after the takeover", lost.Status)
			}
			rig.a.serve(ctx)
			r := rig.a.here(rig.id)
			if r == nil {
				t.Fatal("the session with a turn cut short was not taken up")
			}
			if !fresh {
				if row := rig.row(t, c.admission); row.Status != authority.AdmissionUnknown || rig.wire.count() != 0 {
					t.Fatalf("a turn picked up too often ran again: %s after %d requests", row.Status, rig.wire.count())
				}
				if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
					t.Fatalf("/continue said %q, %v", note, err)
				}
			}
			rows := rig.until(t, "the turn cut short settled", settled("write it down", authority.OutcomeCompleted))
			if row := saying(rows, "write it down"); row.ID != c.admission || row.Attempts != 2 {
				t.Errorf("the turn cut short left %s", described(rows))
			}
			if !strings.Contains(rig.wire.lastSystem(), "Answer in verse.") {
				t.Errorf("the turn picked up was sent %q", rig.wire.lastSystem())
			}
			tk := newTicket()
			if err := rig.a.wrote(ctx, rig.id, writing{text: "and then", surface: "tui", turn: tk}); err != nil {
				t.Fatal(err)
			}
			turnOver(t, tk)
			if strings.Contains(rig.wire.lastSystem(), "Answer in verse.") {
				t.Errorf("what the run asked held for the next turn: %q", rig.wire.lastSystem())
			}
		})
	}
}

// A turn cut short after it wrote its answer lost only its settlement, so its pick-up never runs it again: in a session no chat app talks
// to it is settled at once as interrupted, and in one a chat app route names it is left to the chat app, which keeps the answer as owed and
// settles it. A turn whose transcript ends with the user's message, or with an answer written before the turn started, is resumed as before
func TestATurnCutShortAfterItsAnswerIsNeverRunAgain(t *testing.T) {
	// cut claims the turn, writes the transcript it ends with and cuts it short as a stop does, then picks the session's work up again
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
			t.Fatalf("the turn was not cut short: %v", err)
		}
		if lost := rig.row(t, c.admission); lost.Status != authority.AdmissionUnknown {
			t.Fatalf("the turn is %s after it was cut short", lost.Status)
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
	// The transcript still ends with the answer, with no note of a resumed turn after it
	untouched := func(t *testing.T, rig *ledgerRig) {
		t.Helper()
		messages, err := rig.store.Messages(t.Context(), rig.id, sessions.Model)
		if err != nil {
			t.Fatal(err)
		}
		if n := len(messages); n == 0 || messages[n-1].GetText() != "Written down." || rig.wire.count() != 0 {
			t.Fatalf("the answered turn ran again: %d requests, the transcript ends %v", rig.wire.count(), messages)
		}
	}
	t.Run("no chat app", func(t *testing.T) {
		rig := ledgered(t, false)
		c := cut(t, rig, false, asked(), answer())
		untouched(t, rig)
		if row := rig.row(t, c.admission); row.Status != authority.AdmissionTerminal || row.Outcome != authority.OutcomeInterrupted ||
			row.Attempts != 1 {
			t.Fatalf("the answered turn is %s %s after %d attempts", row.Status, row.Outcome, row.Attempts)
		}
	})
	t.Run("a chat app route", func(t *testing.T) {
		rig := ledgered(t, false)
		c := cut(t, rig, true, asked(), answer())
		untouched(t, rig)
		if row := rig.row(t, c.admission); row.Status != authority.AdmissionUnknown || row.Attempts != 1 {
			t.Fatalf("the answered turn the chat app settles is %s after %d attempts", row.Status, row.Attempts)
		}
	})
	t.Run("ends with the user's message", func(t *testing.T) {
		rig := ledgered(t, false)
		c := cut(t, rig, false, asked())
		rows := rig.until(t, "the turn cut short settled", settled("write it down", authority.OutcomeCompleted))
		if row := saying(rows, "write it down"); row.ID != c.admission || row.Attempts != 2 || rig.wire.count() == 0 {
			t.Fatalf("the turn cut short before its answer left %s after %d requests", described(rows), rig.wire.count())
		}
	})
	t.Run("an answer from before the turn", func(t *testing.T) {
		rig := ledgered(t, false)
		earlier := answer()
		earlier.Time = timestamppb.New(time.Now().Add(-time.Hour))
		c := cut(t, rig, false, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "an earlier ask",
			Time: timestamppb.New(time.Now().Add(-2 * time.Hour))}, earlier)
		rows := rig.until(t, "the turn cut short settled", settled("write it down", authority.OutcomeCompleted))
		if row := saying(rows, "write it down"); row.ID != c.admission || row.Attempts != 2 || rig.wire.count() == 0 {
			t.Fatalf("the turn cut short after an earlier answer left %s after %d requests", described(rows), rig.wire.count())
		}
	})
}

// The messages that waited their turn when icebath stopped queue again as the session is taken up, under their rows: a fresh one goes in
// its turn and claims its row, and one icebath may not send by itself is held until the user sends it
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
					t.Fatalf("the message waits held %q among %d, after %d requests", held, queued, rig.wire.count())
				}
				if note, err := rig.a.ReleaseQueue(ctx, rig.id); err != nil || note != "Sending 1 held message now." {
					t.Fatalf("sending the held message said %q, %v", note, err)
				}
			}
			rows := rig.until(t, "the message from before the restart settled", settled("sent before the restart", authority.OutcomeCompleted))
			if row := saying(rows, "sent before the restart"); row.ID != waiting.ID || row.Attempts != 1 || len(rows) != 1 {
				t.Errorf("the message from before the restart left %s", described(rows))
			}
		})
	}
}

// A message taken out of the queue or changed there is cancelled in the ledger, its row kept as a record of it, and a changed message is
// admitted again with its new text, which runs in its turn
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
			t.Fatalf("%q left %s", text, described(rows))
		}
	}
	if len(rows) != 5 {
		t.Fatalf("the ledger holds %s", described(rows))
	}
	release()
	rows = rig.until(t, "the messages left in the queue settled", func(rows []authority.Admission) bool {
		return settled("keep me", authority.OutcomeCompleted)(rows) && settled("changed", authority.OutcomeCompleted)(rows)
	})
	if row := saying(rows, "take me out"); row.Outcome != authority.OutcomeCancelled || row.Attempts != 0 {
		t.Errorf("the message taken out left %s", described(rows))
	}
}

// A turn taken again that no turn of the run runs is cut short again, so /continue picks it up later: one whose run was let go of before
// its turn began, and one taken again while icebath closes, which starts no turn
func TestATurnTakenAgainThatNoTurnRunsIsCutShortAgain(t *testing.T) {
	t.Run("let go of", func(t *testing.T) {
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
		// A turn the process issues itself runs while the turn cut short is taken again behind it
		if err := rig.a.deliver(r, tools.Notice{Text: "The background job finished."}); err != nil {
			t.Fatal(err)
		}
		if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != "Resuming the interrupted reply." {
			t.Fatalf("/continue said %q, %v", note, err)
		}
		if row := rig.row(t, lost.ID); row.Status != authority.AdmissionStarted || row.Attempts != 2 {
			t.Fatalf("the turn taken again is %s after %d attempts", row.Status, row.Attempts)
		}
		rig.a.close(r, "")
		rows := rig.until(t, "the turn taken again cut short again", func(rows []authority.Admission) bool {
			row := saying(rows, "pick me up")
			return row != nil && row.Status == authority.AdmissionUnknown
		})
		release()
		if row := saying(rows, "pick me up"); row.Attempts != 2 {
			t.Errorf("the turn cut short again left %s", described(rows))
		}
		r.mu.Lock()
		again, reclaimed := r.again, r.reclaimed
		r.mu.Unlock()
		if again || reclaimed != nil {
			t.Error("the run let go of still holds the turn taken again")
		}
	})
	t.Run("icebath closing", func(t *testing.T) {
		rig := ledgered(t, false)
		ctx := t.Context()
		r := rig.run(t)
		lost := rig.cut(t, map[string]any{"text": "pick me up"})
		rig.a.cancel()
		if err := rig.a.resume(ctx, rig.store, r, lost); err == nil {
			t.Fatal("a turn was taken again while icebath closes")
		}
		if row := rig.row(t, lost.ID); row.Status != authority.AdmissionUnknown || row.Attempts != 2 {
			t.Errorf("the turn taken again while icebath closes is %s after %d attempts", row.Status, row.Attempts)
		}
		r.mu.Lock()
		again, reclaimed, resuming := r.again, r.reclaimed, r.life.resuming
		r.mu.Unlock()
		if again || reclaimed != nil || resuming != "" {
			t.Error("the run still holds the turn taken again")
		}
	})
}

// The refusals of the ledger and the answers of /continue reach the person in the language the session speaks, from the catalogs icebath
// carries. A turn cut short refuses a window's message, a run's message and a queued command in its words, with errCutOff kept in the
// chain. /continue answers in them and words a refusal of the ledger in them, with that refusal kept in the chain. A full queue refuses a
// window's message and a queued command with the words the language gives the count of its cap. The notice of a message the provider's
// safety filter refused is said in the language by its structural name
func TestLedgerRefusalsSpeakTheSessionLanguage(t *testing.T) {
	german := languages.Carried("de")
	// What German says for a text, which are words of its own
	words := func(text lang.Text) string {
		t.Helper()
		said := german.Say(text)
		if said == text.String() {
			t.Errorf("German has no words of its own for %q", text.String())
		}
		return said
	}
	for _, refusal := range []error{errCutOff, errQueueFull, errSessionBusy} {
		if german.Error(refusal) == refusal.Error() {
			t.Errorf("German has no words of its own for %q", refusal)
		}
	}
	full := german.Error(errQueueFull)
	if !strings.Contains(full, fmt.Sprintf("%d Nachrichten", authority.QueueMax)) {
		t.Errorf("a full queue is said in German as %q", full)
	}
	if notice := german.Copy(refusedNoticeName, refusedNotice); notice == refusedNotice {
		t.Errorf("German has no words of its own for the notice %q", refusedNoticeName)
	}
	rig := ledgered(t, true)
	rig.a.Speaking(func(*config.Config, ...string) *lang.Language { return german })
	ctx := t.Context()
	r := rig.run(t)
	events := watching(t, r)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != words(lang.T("This session has no interrupted reply to resume.")) {
		t.Fatalf("/continue with nothing cut short said %q, %v", note, err)
	}
	rig.cut(t, map[string]any{"text": "finish the report"})
	cutWords := german.Error(errCutOff)
	if err := rig.a.wrote(ctx, rig.id, writing{text: "meanwhile", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, echo("meanwhile")+"\n\n"+refusedMark+cutWords)
	job := &runs.Run{Request: runs.Request{Profile: "default", Session: rig.id, Text: "from a run"}}
	if _, err := rig.a.Drives(nil).Drive(ctx, job); !errors.Is(err, errCutOff) || err.Error() != cutWords {
		t.Errorf("a run's message to a session with a turn cut short was answered %v", err)
	}
	if _, err := rig.a.QueueMessage(ctx, rig.id, "queued behind the cut"); !errors.Is(err, errCutOff) || err.Error() != cutWords {
		t.Errorf("a queued command to a session with a turn cut short was answered %v", err)
	}
	rig.faults.failing(nil, fault.Refuse(fault.ReasonSessionBusy, "session_id", "another turn of the conversation is running"))
	_, err := rig.a.Continue(ctx, rig.id)
	if refusal, ok := fault.Refused(err); !ok || refusal.Reason != fault.ReasonSessionBusy {
		t.Errorf("a refused /continue lost the ledger's refusal: %v", err)
	}
	// A window's /continue words the error in the language its message carries, which is the session language here
	if said := german.Error(err); said == err.Error() || strings.Contains(said, "Couldn't") ||
		!strings.HasSuffix(said, german.Error(errSessionBusy)) {
		t.Errorf("a refused /continue is said in German as %q", said)
	}
	rig.faults.failing(nil, nil)
	release := rig.wire.hold()
	defer release()
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != words(lang.T("Resuming the interrupted reply.")) {
		t.Fatalf("/continue said %q, %v", note, err)
	}
	rig.wire.next(t)
	if note, err := rig.a.Continue(ctx, rig.id); err != nil || note != words(lang.T("The interrupted reply is already resuming.")) {
		t.Errorf("/continue while the turn resumes said %q, %v", note, err)
	}
	release()
	rig.until(t, "the resumed turn settled", settled("finish the report", authority.OutcomeCompleted))
	quiet(t, events)
	for i := range authority.QueueMax {
		rig.admit(t, authority.PrincipalLocal.With("filler"), map[string]any{"text": fmt.Sprintf("filler %d", i)})
	}
	if err := rig.a.wrote(ctx, rig.id, writing{text: "one too many", surface: "tui"}); err != nil {
		t.Fatal(err)
	}
	heard(t, events, echo("one too many")+"\n\n"+refusedMark+full)
	if _, err := rig.a.QueueMessage(ctx, rig.id, "queued past the cap"); err != nil {
		t.Fatal(err)
	}
	heard(t, events, refusedMark+full)
}
