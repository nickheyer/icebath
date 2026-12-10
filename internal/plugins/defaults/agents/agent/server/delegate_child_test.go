package server

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	"github.com/nickheyer/icebath/v2/internal/sessions/workers"
)

// turnStream registers a turn execution for the rig's session and opens its receipt stream.
func turnStream(t *testing.T, g *ledgerRig) *workers.Stream {
	t.Helper()
	ctx := t.Context()
	read, err := g.store.Get(ctx, g.id)
	if err != nil {
		t.Fatal(err)
	}
	execution, secret, generation := workers.TurnExecution(g.id), workers.NewSecret(), authority.Generation(read.GetRuntimeGeneration())
	if _, err := fenced(ctx, g.store, func(epoch authority.Epoch) (workers.Record, error) {
		return g.store.Workers().Register(ctx, epoch, execution, g.id, generation, workers.KindCompute, secret, false)
	}); err != nil {
		t.Fatalf("failed to register turn execution: %v", err)
	}
	stream, err := workers.NewStream(ctx, g.store.Workers(), workers.Opening{Execution: execution, Session: g.id, Generation: generation,
		Proof: secret, Process: g.a.processKey()})
	if err != nil {
		t.Fatalf("failed to open turn stream: %v", err)
	}
	return stream
}

// subagentClaim builds a ChildClaim for a subagent of session with the given concurrency and depth limits.
func subagentClaim(t *testing.T, g *ledgerRig, session, subagent string, children, depth int) workers.ChildClaim {
	t.Helper()
	pid, birth := g.a.identity()
	return workers.ChildClaim{Profile: "default", PID: pid, Birth: birth, Principal: authority.PrincipalSubagent.With(session),
		Subagent: subagent, Transcript: filepath.Join(t.TempDir(), "task-0.log"), Directory: t.TempDir(), Provider: "acme",
		Account: "acct-1", Children: children, Depth: depth}
}

// subagentModel is the model assigned to test subagents.
const subagentModel = "model-a"

// subagentSettings returns base overrides and provider seat state for a test subagent.
func subagentSettings() map[string]any {
	return map[string]any{sessions.OverridesKey: sessions.Overrides{Base: map[string]any{agentconfig.MaxTurns: 7}, Fixed: true},
		seatsKey: map[string]string{"acme": "acct-1"}}
}

// executionEnded reports whether stream's execution has terminated.
func executionEnded(t *testing.T, stream *workers.Stream) bool {
	t.Helper()
	_, err := workers.SessionLifecycle(t.Context(), stream)
	switch {
	case err == nil:
		return false
	case errors.Is(err, fault.ErrStaleGeneration):
		return true
	}
	t.Fatalf("stream check for execution %s failed: %v", stream.At().Execution, err)
	return false
}

// TestReservedSubagentIsAnExecutionOfItsParentsTurn verifies that reserving a synchronous subagent commits a receipt on the parent turn stream and initializes the child session and stream.
func TestReservedSubagentIsAnExecutionOfItsParentsTurn(t *testing.T) {
	g := ledgered(t, false)
	ctx := t.Context()
	turn := turnStream(t, g)
	claim := subagentClaim(t, g, g.id, "sa-0-a1b2", 2, 1)
	session, stream, err := g.a.reserveChild(ctx, g.store, turn, claim, subagentModel, subagentSettings())
	if err != nil {
		t.Fatalf("reserveChild failed: %v", err)
	}
	at := stream.At()
	low, high := workers.Descendants(turn.At().Execution)
	if at.Execution < low || at.Execution >= high || workers.Depth(at.Execution) != 1 {
		t.Errorf("child execution = %s, want depth-1 descendant under %s", at.Execution, turn.At().Execution)
	}
	if at.Session != session || at.Generation != 0 || at.Sequence != 2 {
		t.Errorf("child stream at %+v, want session %s generation 0 sequence 2", at, session)
	}
	if got := turn.At().Sequence; got != 2 {
		t.Errorf("turn stream sequence = %d, want 2 after reservation", got)
	}
	if owner, err := g.store.Workers().ExecutionSession(ctx, at.Execution); err != nil || owner != session {
		t.Errorf("ExecutionSession = (%q, %v), want %s", owner, err, session)
	}
	read, err := g.store.Get(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if read.GetRelation() != sessions.RelationSubagent || read.GetParentId() != g.id || read.GetSource() != sessions.SourceSubagent ||
		read.GetProfile() != claim.Profile {
		t.Errorf("session metadata = (%s, %s, %s, %s), want subagent for %s (%s, %s)", read.GetRelation(), read.GetParentId(),
			read.GetSource(), read.GetProfile(), g.id, sessions.SourceSubagent, claim.Profile)
	}
	if read.GetSubagentId() != claim.Subagent || read.GetTranscriptPath() != claim.Transcript || read.GetDirectory() != claim.Directory ||
		read.GetProvider() != claim.Provider || read.GetAccount() != claim.Account {
		t.Errorf("session fields = (%s, %s, %s, %s, %s), want claim %+v", read.GetSubagentId(), read.GetTranscriptPath(),
			read.GetDirectory(), read.GetProvider(), read.GetAccount(), claim)
	}
	if read.GetModel() != subagentModel {
		t.Errorf("session model = %q, want %s", read.GetModel(), subagentModel)
	}
	var kept map[string]any
	if err := json.Unmarshal([]byte(read.GetModelConfig()), &kept); err != nil {
		t.Fatalf("failed to unmarshal model config JSON: %v", err)
	}
	if kept["_delegate_from"] != g.id {
		t.Errorf("_delegate_from = %v, want %s", kept["_delegate_from"], g.id)
	}
	if got := sessions.OverridesOf(read); got == nil || got.Base[agentconfig.MaxTurns] != float64(7) || !got.Fixed {
		t.Errorf("OverridesOf = %+v, want Base[max_turns]=7 and Fixed=true", got)
	}
	if seats, _ := kept[seatsKey].(map[string]any); seats["acme"] != "acct-1" {
		t.Errorf("seats = %v, want acct-1 for acme", kept[seatsKey])
	}
}

// TestReservationsCountTheDurableRows verifies durable concurrency and depth limits, committed refusal receipts, and slot release after child execution completion.
func TestReservationsCountTheDurableRows(t *testing.T) {
	g := ledgered(t, false)
	ctx := t.Context()
	turn := turnStream(t, g)
	claim := subagentClaim(t, g, g.id, "sa-0-c3d4", 1, 2)
	_, first, err := g.a.reserveChild(ctx, g.store, turn, claim, "", subagentSettings())
	if err != nil {
		t.Fatalf("first reserveChild failed: %v", err)
	}
	_, _, err = g.a.reserveChild(ctx, g.store, turn, claim, "", subagentSettings())
	refused, ok := errors.AsType[*refusedChild](err)
	if !ok || refused.reason != childRefusal(workers.RefusedCapacity, 0, claim) || !strings.Contains(refused.reason, "already runs 1 subagent") {
		t.Fatalf("second reserveChild err = %v, want capacity refusal", err)
	}
	if got := turn.At().Sequence; got != 3 {
		t.Errorf("turn stream sequence = %d after refused reservation, want 3", got)
	}
	(&child{a: g.a, stream: first}).closeExecution()
	if !executionEnded(t, first) {
		t.Fatal("first subagent execution did not end on closeExecution")
	}
	_, second, err := g.a.reserveChild(ctx, g.store, turn, claim, "", subagentSettings())
	if err != nil {
		t.Fatalf("reserveChild after first completed failed: %v", err)
	}
	below := second.At()
	deep := subagentClaim(t, g, below.Session, "sa-0-e5f6", 2, 1)
	_, _, err = g.a.reserveChild(ctx, g.store, second, deep, "", subagentSettings())
	if refused, ok := errors.AsType[*refusedChild](err); !ok || refused.reason != depthRefusal(1, 1) {
		t.Fatalf("grandchild reserveChild at depth limit err = %v, want depth refusal", err)
	}
	deep.Depth = 2
	_, grandchild, err := g.a.reserveChild(ctx, g.store, second, deep, "", subagentSettings())
	if err != nil {
		t.Fatalf("grandchild reserveChild with depth=2 failed: %v", err)
	}
	low, high := workers.Descendants(below.Execution)
	if at := grandchild.At().Execution; at < low || at >= high || workers.Depth(at) != 2 {
		t.Errorf("grandchild execution = %s, want depth-2 descendant under %s", at, below.Execution)
	}
	if levels := (&run{child: &child{stream: second}}).levels(); levels != 1 {
		t.Errorf("subagent run levels = %d, want 1", levels)
	}
	if got := childRefusal("queue_full", 0, claim); got != "The session store refused to start the subagent (queue_full)." {
		t.Errorf("childRefusal(queue_full) = %q", got)
	}
}

// TestClosingSessionStartsNoSubagents verifies that draining sessions reject synchronous reservations via receipt and reject background spawns before creation.
func TestClosingSessionStartsNoSubagents(t *testing.T) {
	g := ledgered(t, false)
	ctx := t.Context()
	turn := turnStream(t, g)
	claim := subagentClaim(t, g, g.id, "sa-0-a7b8", 2, 1)
	settings := subagentSettings()
	recorded, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	// A run absent from Agent.runs represents a closing session.
	gone := &run{child: &child{stream: turn}}
	_, _, err = g.a.childExecution(ctx, &batch{a: g.a, parent: gone}, claim, subagentModel, settings, string(recorded))
	if refused, ok := errors.AsType[*refusedChild](err); !ok || refused.reason != closingChild {
		t.Fatalf("in-turn childExecution on closing session err = %v, want closingChild", err)
	}
	if got := turn.At().Sequence; got != 2 {
		t.Errorf("turn stream sequence = %d after closing refusal, want 2", got)
	}
	background := &batch{a: g.a, parent: &run{}, detached: true}
	_, _, err = g.a.childExecution(ctx, background, claim, subagentModel, settings, string(recorded))
	if refused, ok := errors.AsType[*refusedChild](err); !ok || refused.reason != closingChild {
		t.Fatalf("background childExecution on closing session err = %v, want closingChild", err)
	}
}

// TestBackgroundSubagentOutlivesTheTurn verifies that registered background subagents run in detached executions that survive parent turn completion.
func TestBackgroundSubagentOutlivesTheTurn(t *testing.T) {
	g := ledgered(t, false)
	ctx := t.Context()
	turn := turnStream(t, g)
	claim := subagentClaim(t, g, g.id, "sa-0-c9d0", 2, 1)
	recorded, err := json.Marshal(subagentSettings())
	if err != nil {
		t.Fatal(err)
	}
	root := turn.At().Execution
	session, background, err := g.a.registerChild(ctx, g.store, root, "deleg_ab12", g.id, claim, subagentModel, string(recorded))
	if err != nil {
		t.Fatalf("registerChild failed: %v", err)
	}
	id := background.At().Execution
	low, high := workers.Descendants(root)
	if !strings.HasPrefix(id, root+unitSeparator+"deleg_ab12"+workers.ChildSeparator) || workers.Depth(id) != 1 || id >= low && id < high {
		t.Errorf("background execution = %s, want detached child execution below %s", id, root)
	}
	read, err := g.store.Get(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if read.GetRelation() != sessions.RelationSubagent || read.GetParentId() != g.id || read.GetSubagentId() != claim.Subagent ||
		read.GetModel() != subagentModel || sessions.OverridesOf(read) == nil {
		t.Errorf("background session = %+v, want subagent for %s with model %s and overrides", read, g.id, subagentModel)
	}
	_, reserved, err := g.a.reserveChild(ctx, g.store, turn, subagentClaim(t, g, g.id, "sa-1-e1f2", 2, 1), "", subagentSettings())
	if err != nil {
		t.Fatalf("reserveChild failed: %v", err)
	}
	if err := workers.Finish(ctx, turn); err != nil {
		t.Fatalf("Finish(turn) failed: %v", err)
	}
	if !executionEnded(t, reserved) {
		t.Error("reserved subagent execution stayed active after parent turn ended")
	}
	if executionEnded(t, background) {
		t.Fatal("background subagent execution ended with parent turn")
	}
	(&child{a: g.a, stream: background}).closeExecution()
	if !executionEnded(t, background) {
		t.Error("background subagent execution did not end on closeExecution")
	}
}

// TestTreeLimitsComeFromTheTopOfTheTree verifies that spawn-tree concurrency and depth limits are inherited from the root run rather than overridden by child settings.
func TestTreeLimitsComeFromTheTopOfTheTree(t *testing.T) {
	dir := t.TempDir()
	cfg := config.New(dir)
	t.Cleanup(func() { cfg.Close() })
	delegation.New(cfg)
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	a := &Agent{ctx: t.Context(), config: cfg, tree: newSpawnTree()}
	top := &run{profile: "default", overrides: &sessions.Overrides{Values: map[string]any{delegationconfig.MaxSpawnDepth: 3,
		delegationconfig.MaxConcurrent: 4}}}
	below := &run{profile: "default", overrides: &sessions.Overrides{Values: map[string]any{delegationconfig.MaxSpawnDepth: 9,
		delegationconfig.MaxConcurrent: 7}}, child: &child{parent: top}}
	want := treeLimit{children: 4, depth: 3}
	if got := a.limitOf(top); got != want {
		t.Errorf("limitOf(top) = %+v, want %+v", got, want)
	}
	if got := a.limitOf(below); got != want {
		t.Errorf("limitOf(below) = %+v, want root limits %+v", got, want)
	}
	if levels := top.levels(); levels != 0 {
		t.Errorf("top.levels() = %d, want 0", levels)
	}
}
