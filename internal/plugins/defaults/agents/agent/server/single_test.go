package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"connectrpc.com/connect/v2/connectinprocess"

	"github.com/lotekrelay/icebath/v2/internal/approvals"
	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/models"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentfailure "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/failure"
	sqliteconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/config"
	sqlitesessions "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/sessions/sqlite/sessions"
	"github.com/lotekrelay/icebath/v2/internal/projects"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/surface"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/trajectories"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	"github.com/lotekrelay/icebath/v2/internal/web"
	"github.com/lotekrelay/icebath/v2/internal/worktrees"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1/agentv1connect"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// metered is a model transport for the tests of runs: it answers each request of a session with the reply it holds and the tokens it
// reports, holds the requests while held, and tells the test the message each request answers.
type metered struct {
	mu      sync.Mutex
	reply   string
	used    provider.Usage
	gate    chan struct{}
	arrived chan string
}

func (w *metered) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return meteredClient{wire: w, route: route}, nil
	}}
}

type meteredClient struct {
	wire  *metered
	route provider.Route
}

func (c meteredClient) Route() provider.Route { return c.route }

func (c meteredClient) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	if request.SessionID == "" {
		return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: `{"title": "Greeting"}`}, FinishReason: "stop"}, nil
	}
	last := ""
	for _, message := range request.Messages {
		if message.GetRole() == sessionsv1.Role_ROLE_USER {
			last = message.GetText()
		}
	}
	w := c.wire
	w.mu.Lock()
	gate, reply, used := w.gate, w.reply, w.used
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
	return &provider.Response{Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: reply}, FinishReason: "stop",
		Usage: &used}, nil
}

// answer makes the following requests answer with reply and report used.
func (w *metered) answer(reply string, used provider.Usage) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.reply, w.used = reply, used
}

// hold holds the requests of sessions until the returned release runs.
func (w *metered) hold() func() {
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

// next waits for the next request of a session and returns the message it answers, failing the test after five seconds.
func (w *metered) next(t *testing.T) string {
	t.Helper()
	select {
	case text := <-w.arrived:
		return text
	case <-time.After(5 * time.Second):
		t.Fatal("no request reached the provider")
	}
	return ""
}

// soloRig is an agent served over Connect in this process and over the network, with a session store, the settings of runs, and a
// metered model.
type soloRig struct {
	a     *Agent
	cfg   *config.Config
	store sessions.Store
	wire  *metered
	srv   *server.Server
	ts    *httptest.Server
	probe *ctxRunner
	dir   string
}

func newSoloRig(t *testing.T) *soloRig {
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
	launchconfig.Register(cfg)
	terminalconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	srv := server.New(cfg)
	probe := &ctxRunner{}
	srv.Register(probe)
	wire := &metered{reply: "ok", arrived: make(chan string, 256)}
	providers := provider.New(cfg)
	providers.Register(ledgerSpecs{})
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	wires := transport.New(cfg)
	wires.Register(wire)
	toolset := tools.New(cfg, nil)
	agentconfig.Register(cfg, providers.Options, func(*config.Config) func() []config.Option { return func() []config.Option { return nil } },
		providers.Kept, nil)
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
	store, err := host.Current()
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
	return &soloRig{a: a, cfg: cfg, store: store, wire: wire, srv: srv, ts: ts, probe: probe, dir: dir}
}

// local returns an agent client over this process's own connection to its server.
func (w *soloRig) local() agentv1connect.AgentServiceClient {
	return agentv1connect.NewAgentServiceClient(connect.NewClient(connectinprocess.New(w.srv.Services())))
}

// remote returns an agent client over the network, in the window named window.
func (w *soloRig) remote(window string) agentv1connect.AgentServiceClient {
	return agentv1connect.NewAgentServiceClient(connect.NewClient(connecthttp.NewTransport(w.ts.Client(), w.ts.URL),
		windowHeaderInterceptor(window)))
}

// own runs fn with the context of a call this process makes to its own server and returns what fn returns.
func (w *soloRig) own(fn func(context.Context) error) error {
	w.probe.mu.Lock()
	w.probe.fn = fn
	w.probe.mu.Unlock()
	var res agentv1.StopResponse
	conn := connect.NewClient(connectinprocess.New(w.srv.Services()))
	return conn.CallUnary(context.Background(), connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: probeProcedure},
		&agentv1.StopRequest{}, &res)
}

// made creates a session of the default profile on surface source in dir, titled title, holding one message of the person.
func (w *soloRig) made(t *testing.T, source, dir, title string) string {
	t.Helper()
	session, err := w.store.Create(t.Context(), &sessionsv1.Session{Profile: "default", Source: source, Directory: dir, Title: title},
		&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "Hello."})
	if err != nil {
		t.Fatal(err)
	}
	return session.GetId()
}

// runEvents runs request through client and returns the events of the run until its stream ends.
func runEvents(ctx context.Context, client agentv1connect.AgentServiceClient, request *agentv1.RunRequest) ([]*agentv1.RunEvent, error) {
	stream, err := client.Run(ctx, request)
	if err != nil {
		return nil, err
	}
	defer stream.Close()
	var events []*agentv1.RunEvent
	for {
		event, err := stream.Receive()
		switch {
		case errors.Is(err, io.EOF):
			return events, nil
		case err != nil:
			return events, err
		}
		events = append(events, event)
	}
}

// finalOf returns the result the events of a run end with.
func finalOf(t *testing.T, events []*agentv1.RunEvent) *agentv1.RunResult {
	t.Helper()
	if len(events) < 2 || events[0].GetStarted() == nil {
		t.Fatalf("run events = %v, want a started event first and a result last", events)
	}
	result := events[len(events)-1].GetResult()
	if result == nil {
		t.Fatalf("last run event = %v, want the result", events[len(events)-1])
	}
	return result
}

// ended waits until session id ended and returns why, failing the test after five seconds.
func (w *soloRig) ended(t *testing.T, id string) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		session, err := w.store.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		if session.GetEnded() != nil {
			return session.GetEndReason()
		}
		if time.Now().After(deadline) {
			t.Fatalf("session %s never ended", id)
		}
	}
}

// chained is a session store holding the sessions of a continuation chain.
type chained struct {
	sessions.Store
	by map[string]*sessionsv1.Session
}

func (c chained) Get(_ context.Context, id string) (*sessionsv1.Session, error) {
	if session, ok := c.by[id]; ok {
		return session, nil
	}
	return nil, sessions.ErrNotFound
}

// TestRunUsageSumsTheSessionsACompressionContinuedItIn verifies usage aggregation across compression continuation chains.
func TestRunUsageSumsTheSessionsACompressionContinuedItIn(t *testing.T) {
	t.Parallel()
	began := &sessionsv1.Session{Id: "s1", Usage: &sessionsv1.Usage{Input: 100, Output: 10, ApiCalls: 3},
		Helpers: map[string]*sessionsv1.Usage{"title": {Input: 20, ApiCalls: 2}}}
	middle := &sessionsv1.Session{Id: "s2", ParentId: "s1", Relation: sessions.RelationContinuation,
		Usage: &sessionsv1.Usage{Input: 40, Output: 4, ApiCalls: 1}, Helpers: map[string]*sessionsv1.Usage{"compression": {Input: 7, ApiCalls: 1}}}
	last := &sessionsv1.Session{Id: "s3", ParentId: "s2", Relation: sessions.RelationContinuation,
		Usage: &sessionsv1.Usage{Input: 5, Output: 1, ApiCalls: 1}, Helpers: map[string]*sessionsv1.Usage{"title": {Input: 3, ApiCalls: 1}}}
	before := baseline{session: "s1", usage: &sessionsv1.Usage{Input: 60, Output: 6, ApiCalls: 1},
		helpers: map[string]*sessionsv1.Usage{"title": {Input: 15, ApiCalls: 1}}}
	store := chained{by: map[string]*sessionsv1.Session{"s1": began, "s2": middle, "s3": last}}
	chain := before.chainOf(t.Context(), store, last)
	if len(chain) != 3 || chain[0] != last || chain[1] != middle || chain[2] != began {
		t.Fatalf("chainOf() = %v, want [s3 s2 s1]", chain)
	}
	own, byTask, aux := before.split(chain)
	if own.GetInput() != 85 || own.GetOutput() != 9 || own.GetApiCalls() != 4 {
		t.Errorf("own usage = %v, want 85 input, 9 output, 4 calls", own)
	}
	if title := byTask["title"]; title.GetInput() != 8 || title.GetApiCalls() != 2 {
		t.Errorf("title usage = %v, want 8 input, 2 calls", title)
	}
	if compression := byTask["compression"]; compression.GetInput() != 7 || compression.GetApiCalls() != 1 {
		t.Errorf("compression usage = %v, want 7 input, 1 call", compression)
	}
	if aux.GetInput() != 15 || aux.GetApiCalls() != 3 {
		t.Errorf("aux usage = %v, want 15 input, 3 calls", aux)
	}
	// Single-segment usage subtracts pre-run counters.
	if own := before.whole(before.chainOf(t.Context(), store, began)); own.GetInput() != 40 || own.GetOutput() != 4 || own.GetApiCalls() != 2 {
		t.Errorf("single-segment usage = %v, want 40 input, 4 output, 2 calls", own)
	}
	// Broken chains fall back to only the final segment.
	broken := chained{by: map[string]*sessionsv1.Session{"s3": last}}
	chain = before.chainOf(t.Context(), broken, last)
	if len(chain) != 1 || chain[0] != last {
		t.Fatalf("broken chainOf() = %v, want [s3]", chain)
	}
	if own := before.whole(chain); own.GetInput() != 5 || own.GetOutput() != 1 || own.GetApiCalls() != 1 {
		t.Errorf("broken usage = %v, want 5 input, 1 output, 1 call", own)
	}
	// Nil session reports zero usage.
	if own := before.whole(before.chainOf(t.Context(), broken, nil)); own.GetInput() != 0 || own.GetApiCalls() != 0 {
		t.Errorf("nil-session usage = %v, want zero", own)
	}
}

// TestTheHeadlessClientReadsACutReplyAsUnfinished verifies that truncated or stream-dropped turns are reported as partial with
// retryable verdicts, and a completed reply as completed.
func TestTheHeadlessClientReadsACutReplyAsUnfinished(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, exit, code string
		partial          bool
	}{
		{"output limit truncation", agentfailure.ExitTruncated, "truncated", true},
		{"output limit truncation with suffix", agentfailure.ExitTruncated + "(the reply hit its output limit)", "truncated", true},
		{"stream dropped mid tool call", agentfailure.ExitCallDropped, "timeout", true},
		{"completed reply", "text_response(finish_reason=stop)", "", false},
	} {
		o := &solo{exit: c.exit, reply: "The first half of the answer"}
		if o.partial() != c.partial || o.unfinished() != c.partial || o.completed() == c.partial || o.failed() {
			t.Errorf("%s: partial=%v unfinished=%v completed=%v failed=%v", c.name, o.partial(), o.unfinished(), o.completed(), o.failed())
		}
		want := agentv1.RunVerdict_RUN_VERDICT_COMPLETED
		if c.partial {
			want = agentv1.RunVerdict_RUN_VERDICT_PARTIAL
		}
		if got := o.outcome(); got != want {
			t.Errorf("%s: outcome() = %v, want %v", c.name, got, want)
		}
		code, retryable, named := o.verdict()
		if c.code == "" {
			if named {
				t.Errorf("%s: got verdict %s, want empty", c.name, code)
			}
			continue
		}
		if !named || code != c.code || !retryable {
			t.Errorf("%s: verdict() = (%s, %v, %v), want (%s, true, true)", c.name, code, retryable, named, c.code)
		}
	}
	// A reply that hit its step limit is unfinished, one that said nothing is empty, and a stop outranks everything but waiting.
	for name, row := range map[string]struct {
		o    *solo
		want agentv1.RunVerdict
	}{
		"step limit":     {&solo{exit: agentfailure.ExitSteps, reply: "Half."}, agentv1.RunVerdict_RUN_VERDICT_UNFINISHED},
		"budget":         {&solo{exit: agentfailure.ExitBudget, reply: "Half."}, agentv1.RunVerdict_RUN_VERDICT_UNFINISHED},
		"nothing said":   {&solo{exit: "text_response(finish_reason=stop)"}, agentv1.RunVerdict_RUN_VERDICT_EMPTY},
		"failed":         {&solo{failure: "The provider failed.", reply: "Half."}, agentv1.RunVerdict_RUN_VERDICT_FAILED},
		"stopped":        {&solo{stopped: true, failure: "The provider failed."}, agentv1.RunVerdict_RUN_VERDICT_INTERRUPTED},
		"cut":            {&solo{cut: true}, agentv1.RunVerdict_RUN_VERDICT_INTERRUPTED},
		"waiting":        {&solo{waiting: waitingApproval, stopped: true}, agentv1.RunVerdict_RUN_VERDICT_WAITING_FOR_INPUT},
		"failure card":   {&solo{card: &agentv1.Failure{Code: "rate_limit", Retryable: true, Message: "Slow down."}}, agentv1.RunVerdict_RUN_VERDICT_FAILED},
		"steps and fail": {&solo{exit: agentfailure.ExitSteps, failure: "No more."}, agentv1.RunVerdict_RUN_VERDICT_FAILED},
	} {
		if got := row.o.outcome(); got != row.want {
			t.Errorf("%s: outcome() = %v, want %v", name, got, row.want)
		}
	}
	carded := &solo{card: &agentv1.Failure{Code: "rate_limit", Retryable: true, Message: "Slow down."}}
	if why := carded.why(); why != "Slow down." {
		t.Errorf("why() of a failure card = %q, want its words", why)
	}
	if code, retryable, named := carded.verdict(); !named || code != "rate_limit" || !retryable {
		t.Errorf("verdict() of a failure card = (%s, %v, %v), want (rate_limit, true, true)", code, retryable, named)
	}
}

// TestLaunchesReadValuesInUse verifies that a run's stop grace and the client variables its sessions pass on are the values the
// session's settings have in use: references expanded, a space-separated variable read as a list, and the session's own value first.
func TestLaunchesReadValuesInUse(t *testing.T) {
	w := newSoloRig(t)
	ctx := t.Context()
	settings := w.cfg.In("default")
	t.Setenv("ICEBATH_TEST_GRACE", "3")
	t.Setenv("ICEBATH_TEST_PASS", "AWS_PROFILE KUBECONFIG")
	if err := settings.Set(launchconfig.SignalGrace, "${ICEBATH_TEST_GRACE}"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(terminalconfig.ClientEnvPassthrough, []any{"AWS_PROFILE", "KUBECONFIG"}); err != nil {
		t.Fatal(err)
	}
	r, err := w.a.run(w.made(t, surface.CLI, w.dir, ""))
	if err != nil {
		t.Fatal(err)
	}
	if grace := w.a.graceOf(r); grace != 3*time.Second {
		t.Fatalf("graceOf() = %v, want 3s", grace)
	}
	if names := w.a.settings(r).GetStringSlice(terminalconfig.ClientEnvPassthrough); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("passthrough = %v, want [AWS_PROFILE KUBECONFIG]", names)
	}
	// A space-delimited variable expands into a list.
	if err := settings.Set(terminalconfig.ClientEnvPassthrough, "${ICEBATH_TEST_PASS}"); err != nil {
		t.Fatal(err)
	}
	if names := w.a.settings(r).GetStringSlice(terminalconfig.ClientEnvPassthrough); !slices.Equal(names, []string{"AWS_PROFILE", "KUBECONFIG"}) {
		t.Fatalf("passthrough = %v, want [AWS_PROFILE KUBECONFIG]", names)
	}
	// The session's own value is the one in use.
	if err := w.a.keepOwn(ctx, r, map[string]any{launchconfig.SignalGrace: 2}); err != nil {
		t.Fatal(err)
	}
	if grace := w.a.graceOf(r); grace != 2*time.Second {
		t.Fatalf("graceOf() with the session's own value = %v, want 2s", grace)
	}
}

// TestARunCompletesWithItsReplyAndUsage verifies a run that completes: the started event names the session it made, the turn's events
// stream, and the result carries the reply, the tokens the run used and the route, after which the session the run made is left. A
// quiet run sends only its start and its result.
func TestARunCompletesWithItsReplyAndUsage(t *testing.T) {
	w := newSoloRig(t)
	ctx := t.Context()
	w.wire.answer("All done.", provider.Usage{Input: 30, Output: 12})
	events, err := runEvents(ctx, w.local(), &agentv1.RunRequest{Profile: "default", Text: "Finish the task.", Directory: w.dir})
	if err != nil {
		t.Fatal(err)
	}
	result := finalOf(t, events)
	started := events[0].GetStarted()
	if started.GetSessionId() == "" || !started.GetCreated() || started.GetProfile() != "default" || started.GetModel() != "a1" {
		t.Fatalf("started = %v, want a session the run made on model a1", started)
	}
	if result.GetVerdict() != agentv1.RunVerdict_RUN_VERDICT_COMPLETED || result.GetReply() != "All done." ||
		result.GetSessionId() != started.GetSessionId() || result.GetFailure() != "" || result.GetWaitingOn() != "" || result.GetModel() != "a1" {
		t.Fatalf("result = %v, want the completed reply in the session the run made", result)
	}
	if used := result.GetUsage(); used.GetInput() != 30 || used.GetOutput() != 12 || used.GetApiCalls() != 1 {
		t.Errorf("result usage = %v, want 30 input, 12 output, 1 call", used)
	}
	asked, replied, bounded := false, false, false
	for _, event := range events[1 : len(events)-1] {
		watched := event.GetWatched()
		if watched == nil {
			t.Fatalf("run event %v between the start and the result, want a watched event", event)
		}
		switch {
		case watched.GetMessage().GetRole() == sessionsv1.Role_ROLE_USER && watched.GetMessage().GetText() == "Finish the task.":
			asked = true
		case watched.GetMessage().GetRole() == sessionsv1.Role_ROLE_ASSISTANT && watched.GetMessage().GetText() == "All done.":
			replied = true
		case watched.GetTurn() != nil:
			bounded = true
		case watched.GetSnapshotEnd() != nil:
			t.Errorf("a run streamed a snapshot_end event")
		}
	}
	if !asked || !replied || !bounded {
		t.Errorf("watched events held the message %v, the reply %v and the turn's end %v, want all three", asked, replied, bounded)
	}
	if why := w.ended(t, started.GetSessionId()); why != EndClientClose {
		t.Errorf("the session the run made ended for %q, want %q", why, EndClientClose)
	}
	if session, err := w.store.Get(ctx, started.GetSessionId()); err != nil || session.GetSource() != surface.CLI ||
		session.GetDirectory() != w.dir {
		t.Errorf("the session the run made = %v, %v, want a cli session in %s", session, err, w.dir)
	}
	quiet, err := runEvents(ctx, w.local(), &agentv1.RunRequest{Profile: "default", Text: "Again, quietly.", Quiet: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(quiet) != 2 || finalOf(t, quiet).GetReply() != "All done." {
		t.Errorf("quiet run events = %v, want only the start and the result", quiet)
	}
}

// TestARunWaitingForAnApprovalLeavesItsSessionOpen verifies that a run whose reply asks for an approval ends waiting for input and
// leaves the session it made open for a client to answer.
func TestARunWaitingForAnApprovalLeavesItsSessionOpen(t *testing.T) {
	w := newSoloRig(t)
	ctx := t.Context()
	release := w.wire.hold()
	t.Cleanup(release)
	stream, err := w.local().Run(ctx, &agentv1.RunRequest{Profile: "default", Text: "Reset everything.", Directory: w.dir})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	first, err := stream.Receive()
	if err != nil {
		t.Fatal(err)
	}
	id := first.GetStarted().GetSessionId()
	if id == "" {
		t.Fatalf("first run event = %v, want the started event", first)
	}
	w.wire.next(t)
	r := w.a.here(id)
	if r == nil {
		t.Fatal("the run's session has no run in this process")
	}
	asking, stop := context.WithCancel(ctx)
	defer stop()
	go w.a.approvals.Confirm(asking, approvals.Context{Session: id, Config: w.a.settings(r), Source: "tui", Viewer: true,
		Viewing: func() bool { return true }}, "reset", "clear the session")
	var last *agentv1.RunEvent
	for {
		event, err := stream.Receive()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		last = event
	}
	result := last.GetResult()
	if result.GetVerdict() != agentv1.RunVerdict_RUN_VERDICT_WAITING_FOR_INPUT || result.GetWaitingOn() != waitingApproval ||
		result.GetSessionId() != id {
		t.Fatalf("result = %v, want a run waiting for an approval in %s", result, id)
	}
	if session, err := w.store.Get(ctx, id); err != nil || session.GetEnded() != nil {
		t.Errorf("the session of a waiting run = %v, %v, want it open", session, err)
	}
	if len(w.a.approvals.Pending(id)) == 0 {
		t.Error("the approval the run waits for is no longer pending")
	}
	w.a.approvals.Resolve(id, approvals.Answer{Choice: approvals.Deny, All: true})
	release()
}

// TestACancelledRunIsInterrupted verifies that a run whose stream ends stops its reply and ends interrupted.
func TestACancelledRunIsInterrupted(t *testing.T) {
	w := newSoloRig(t)
	release := w.wire.hold()
	t.Cleanup(release)
	svc := &service{agent: w.a}
	cancels := make(chan context.CancelFunc, 1)
	results := make(chan []*agentv1.RunEvent, 1)
	failed := make(chan error, 1)
	go func() {
		var mu sync.Mutex
		var got []*agentv1.RunEvent
		err := w.own(func(ctx context.Context) error {
			ctx, cancel := context.WithCancel(ctx)
			cancels <- cancel
			return svc.runTo(ctx, &agentv1.RunRequest{Profile: "default", Text: "Take your time.", Directory: w.dir},
				func(event *agentv1.RunEvent) error {
					mu.Lock()
					defer mu.Unlock()
					got = append(got, event)
					return nil
				})
		})
		failed <- err
		mu.Lock()
		defer mu.Unlock()
		results <- got
	}()
	var cancel context.CancelFunc
	select {
	case cancel = <-cancels:
	case <-time.After(5 * time.Second):
		t.Fatal("the run never started")
	}
	// A run that ends before the model is asked fails the test at once with its error, instead of waiting for a request that never comes.
	select {
	case <-w.wire.arrived:
	case err := <-failed:
		t.Fatalf("the run ended before it asked the model: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("no request reached the provider")
	}
	cancel()
	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("the cancelled run never ended")
	}
	result := finalOf(t, <-results)
	if result.GetVerdict() != agentv1.RunVerdict_RUN_VERDICT_INTERRUPTED || result.GetReply() != "" {
		t.Fatalf("result = %v, want an interrupted run without a reply", result)
	}
	if why := w.ended(t, result.GetSessionId()); why != EndClientClose {
		t.Errorf("the session the interrupted run made ended for %q, want %q", why, EndClientClose)
	}
}

// TestARunCountsWhatItUsedAcrossTheSessionsACompactionContinuedItIn verifies a run's usage from the stored sessions of its chain: what
// its session used before it is left out, the session a compaction continued it into is added, and a helper task that ran during it is
// counted by task.
func TestARunCountsWhatItUsedAcrossTheSessionsACompactionContinuedItIn(t *testing.T) {
	w := newSoloRig(t)
	ctx := t.Context()
	first := w.made(t, surface.CLI, w.dir, "")
	if err := w.store.Own(ctx, first); err != nil {
		t.Fatal(err)
	}
	spend := func(id string, input, output int64) {
		t.Helper()
		if err := w.store.QueueUsage(ctx, id, sessions.UsageDelta{Tokens: sessions.TokenCounts{Input: input, Output: output}, Calls: 1,
			Route: &sessions.BillingRoute{Model: "model-a", HasModel: true}}); err != nil {
			t.Fatal(err)
		}
		if !w.store.FlushUsage(ctx, sessions.UsageFlushWait) {
			t.Fatal("usage failed to flush")
		}
	}
	helped := func(id, task string, input int64) {
		t.Helper()
		if err := w.store.AuxiliaryUsage(ctx, id, task, sessions.AuxiliaryCall{Model: "model-a", Tokens: sessions.TokenCounts{Input: input},
			Calls: 1, Profile: "default"}); err != nil {
			t.Fatal(err)
		}
		if !w.store.FlushUsage(ctx, sessions.UsageFlushWait) {
			t.Fatal("usage failed to flush")
		}
	}
	spend(first, 50, 5)
	helped(first, "title_generation", 9)
	before := w.a.baselineOf(ctx, first)
	spend(first, 20, 2)
	_, _, revision, err := w.store.TranscriptMark(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	second, err := w.store.Continue(ctx, first, revision, &sessionsv1.Session{}, []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER,
		Text: "So far.", Summary: true}})
	if err != nil {
		t.Fatal(err)
	}
	spend(second.GetId(), 30, 3)
	helped(second.GetId(), "compression", 4)
	own, byTask, aux := w.a.spentSince(ctx, before, second.GetId())
	if own.GetInput() != 50 || own.GetOutput() != 5 || own.GetApiCalls() != 2 {
		t.Errorf("own usage = %v, want 50 input, 5 output, 2 calls", own)
	}
	if _, titled := byTask["title_generation"]; titled || byTask["compression"].GetInput() != 4 || byTask["compression"].GetApiCalls() != 1 {
		t.Errorf("helper usage = %v, want only the compression the run started", byTask)
	}
	if aux.GetInput() != 4 || aux.GetApiCalls() != 1 {
		t.Errorf("helper total = %v, want 4 input, 1 call", aux)
	}
}

// TestARunFindsTheSessionItNames verifies session_id, ref (an ID, the start of one, a title, or latest), continue_latest, and
// continue_title with create_if_missing, and the refusal of a request that names its session more than one way.
func TestARunFindsTheSessionItNames(t *testing.T) {
	w := newSoloRig(t)
	ctx := t.Context()
	there := t.TempDir()
	notes := w.made(t, surface.CLI, w.dir, "Notes")
	other := w.made(t, surface.CLI, there, "")
	startedOf := func(request *agentv1.RunRequest) *agentv1.RunStarted {
		t.Helper()
		request.Profile = "default"
		events, err := runEvents(ctx, w.local(), request)
		if err != nil {
			t.Fatalf("run %v: %v", request, err)
		}
		finalOf(t, events)
		return events[0].GetStarted()
	}
	for name, row := range map[string]struct {
		request *agentv1.RunRequest
		want    string
	}{
		"continue_latest":      {&agentv1.RunRequest{Text: "Latest there.", ContinueLatest: true, Directory: there}, other},
		"ref latest":           {&agentv1.RunRequest{Text: "Latest there again.", Ref: "latest", Directory: there}, other},
		"ref by title":         {&agentv1.RunRequest{Text: "By title.", Ref: "Notes"}, notes},
		"ref by start":         {&agentv1.RunRequest{Text: "By the start.", Ref: notes[:len(notes)-1]}, notes},
		"session_id":           {&agentv1.RunRequest{Text: "By ID.", SessionId: notes}, notes},
		"continue_title found": {&agentv1.RunRequest{Text: "Titled.", ContinueTitle: "Notes"}, notes},
	} {
		if started := startedOf(row.request); started.GetSessionId() != row.want || started.GetCreated() {
			t.Errorf("%s: started = %v, want the existing session %s", name, started, row.want)
		}
	}
	fresh := startedOf(&agentv1.RunRequest{Text: "Start it.", ContinueTitle: "Fresh", CreateIfMissing: true, Directory: there})
	if !fresh.GetCreated() {
		t.Fatalf("continue_title with create_if_missing = %v, want a session it made", fresh)
	}
	if session, err := w.store.Get(ctx, fresh.GetSessionId()); err != nil || session.GetTitle() != "Fresh" || session.GetDirectory() != there {
		t.Fatalf("the session continue_title made = %v, %v, want one titled Fresh in %s", session, err, there)
	}
	if again := startedOf(&agentv1.RunRequest{Text: "Again.", ContinueTitle: "Fresh"}); again.GetSessionId() != fresh.GetSessionId() ||
		again.GetCreated() {
		t.Errorf("continue_title Fresh = %v, want the session made before", again)
	}
	for name, row := range map[string]struct {
		request *agentv1.RunRequest
		code    connect.Code
	}{
		"a folder with no session":           {&agentv1.RunRequest{Text: "x", ContinueLatest: true, Directory: t.TempDir()}, connect.CodeNotFound},
		"a title nobody has":                 {&agentv1.RunRequest{Text: "x", ContinueTitle: "Missing"}, connect.CodeNotFound},
		"an unknown reference":               {&agentv1.RunRequest{Text: "x", Ref: "no-such-session"}, connect.CodeNotFound},
		"create_if_missing without a title":  {&agentv1.RunRequest{Text: "x", CreateIfMissing: true}, connect.CodeInvalidArgument},
		"two ways":                           {&agentv1.RunRequest{Text: "x", Ref: notes, ContinueLatest: true}, connect.CodeInvalidArgument},
		"a worktree for an existing session": {&agentv1.RunRequest{Text: "x", SessionId: notes, Worktree: new(true)}, connect.CodeInvalidArgument},
		"no message":                         {&agentv1.RunRequest{SessionId: notes}, connect.CodeInvalidArgument},
	} {
		row.request.Profile = "default"
		if _, err := runEvents(ctx, w.local(), row.request); connect.CodeOf(err) != row.code {
			t.Errorf("%s: run error = %v, want %v", name, err, row.code)
		}
	}
}

// TestOnlyANativeRunGoesUnattended verifies the unattended gate: a caller that is not on the server's own computer is refused before
// anything is made, a caller of this process runs unattended in a session the run makes or one made for single answers, and never in a
// session a client shows.
func TestOnlyANativeRunGoesUnattended(t *testing.T) {
	w := newSoloRig(t)
	ctx := t.Context()
	listed := func() int {
		t.Helper()
		found, _, err := w.store.List(ctx, &sessionsv1.Filter{Profile: "default", IncludeEmpty: true, IncludeHidden: true})
		if err != nil {
			t.Fatal(err)
		}
		return len(found)
	}
	before := listed()
	if _, err := runEvents(ctx, w.remote(windowA), &agentv1.RunRequest{Profile: "default", Text: "Do it all.", Unattended: true,
		Directory: w.dir}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("an unattended run over the network = %v, want PermissionDenied", err)
	}
	if after := listed(); after != before {
		t.Errorf("a refused unattended run made %d sessions, want none", after-before)
	}
	events, err := runEvents(ctx, w.local(), &agentv1.RunRequest{Profile: "default", Text: "Do it all.", Unattended: true, Directory: w.dir})
	if err != nil {
		t.Fatal(err)
	}
	if result := finalOf(t, events); result.GetVerdict() != agentv1.RunVerdict_RUN_VERDICT_COMPLETED {
		t.Fatalf("an unattended run of this process = %v, want it completed", result)
	}
	made := events[0].GetStarted().GetSessionId()
	if session, err := w.store.Get(ctx, made); err != nil || session.GetSource() != surface.Oneshot {
		t.Errorf("the session of an unattended run = %v, %v, want a oneshot session", session, err)
	}
	shown := w.made(t, "tui", w.dir, "")
	if _, err := runEvents(ctx, w.local(), &agentv1.RunRequest{Profile: "default", Text: "Do it all.", Unattended: true,
		SessionId: shown}); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Errorf("an unattended run in a session a client shows = %v, want PermissionDenied", err)
	}
	single := w.made(t, surface.CLI, w.dir, "")
	events, err = runEvents(ctx, w.local(), &agentv1.RunRequest{Profile: "default", Text: "Do it all.", Unattended: true, SessionId: single})
	if err != nil {
		t.Fatal(err)
	}
	if result := finalOf(t, events); result.GetVerdict() != agentv1.RunVerdict_RUN_VERDICT_COMPLETED {
		t.Fatalf("an unattended run in a single-answer session = %v, want it completed", result)
	}
	// Nothing an unattended run approved carries past it.
	if r := w.a.here(single); r != nil && r.unattended.Load() {
		t.Error("the session is still unattended after its run ended")
	}
	// A message a client sends never runs unattended, whatever it asks.
	if r := w.a.here(single); r != nil {
		svc := &service{agent: w.a}
		if f, err := svc.sendFlags(ctx, r, &agentv1.SendRequest{SessionId: single, Finite: true}); err != nil || f.unattended {
			t.Errorf("sendFlags of a client's message = %+v, %v, want it attended", f, err)
		}
		if err := svc.unattendedRun(ctx, r, false); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("unattendedRun outside this process = %v, want PermissionDenied", err)
		}
	}
}
