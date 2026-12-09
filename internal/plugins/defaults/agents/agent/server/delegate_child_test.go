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

// turnStream registers an execution for a turn of the rig's session and opens its receipt stream, the stream a turn of the agent writes
// through and reserves its subagents on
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
		t.Fatalf("the execution of the turn was not registered: %v", err)
	}
	stream, err := workers.NewStream(ctx, g.store.Workers(), workers.Opening{Execution: execution, Session: g.id, Generation: generation,
		Proof: secret, Process: g.a.processKey()})
	if err != nil {
		t.Fatalf("the stream of the turn did not open: %v", err)
	}
	return stream
}

// subagentClaim returns the claim of a subagent of the session that the principal names, with the facts its session row keeps and the
// limits given
func subagentClaim(t *testing.T, g *ledgerRig, session, subagent string, children, depth int) workers.ChildClaim {
	t.Helper()
	pid, birth := g.a.identity()
	return workers.ChildClaim{Profile: "default", PID: pid, Birth: birth, Principal: authority.PrincipalSubagent.With(session),
		Subagent: subagent, Transcript: filepath.Join(t.TempDir(), "task-0.log"), Directory: t.TempDir(), Provider: "acme",
		Account: "acct-1", Children: children, Depth: depth}
}

// subagentModel is the model a subagent's route names, which its session starts on
const subagentModel = "model-a"

// subagentSettings is what a subagent's session keeps of the settings it runs with: the settings it was started with and its account
func subagentSettings() map[string]any {
	return map[string]any{sessions.OverridesKey: sessions.Overrides{Base: map[string]any{agentconfig.MaxTurns: 7}, Fixed: true},
		seatsKey: map[string]string{"acme": "acct-1"}}
}

// executionEnded reports whether the execution of the stream ended: the store refuses any write of an execution that ended
func executionEnded(t *testing.T, stream *workers.Stream) bool {
	t.Helper()
	_, err := workers.SessionLifecycle(t.Context(), stream)
	switch {
	case err == nil:
		return false
	case errors.Is(err, fault.ErrStaleGeneration):
		return true
	}
	t.Fatalf("a write of execution %s failed: %v", stream.At().Execution, err)
	return false
}

// TestReservedSubagentIsAnExecutionOfItsParentsTurn checks a subagent of a call that stays in the turn, as upstream's owner reserves a
// delegated child on the parent's own receipt stream: the reservation is the turn's receipt, the store makes the subagent's session with
// the facts the owner keeps for it and a running child execution one reservation below the turn's, and the subagent's own first write
// sets the model it starts on and the settings it runs with beside the mark of the session it was delegated from
func TestReservedSubagentIsAnExecutionOfItsParentsTurn(t *testing.T) {
	g := ledgered(t, false)
	ctx := t.Context()
	turn := turnStream(t, g)
	claim := subagentClaim(t, g, g.id, "sa-0-a1b2", 2, 1)
	session, stream, err := g.a.reserveChild(ctx, g.store, turn, claim, subagentModel, subagentSettings())
	if err != nil {
		t.Fatalf("the subagent was not reserved: %v", err)
	}
	at := stream.At()
	low, high := workers.Descendants(turn.At().Execution)
	if at.Execution < low || at.Execution >= high || workers.Depth(at.Execution) != 1 {
		t.Errorf("the subagent runs as execution %s, want a reservation one level below the turn's %s", at.Execution, turn.At().Execution)
	}
	if at.Session != session || at.Generation != 0 || at.Sequence != 2 {
		t.Errorf("the subagent's stream writes at %+v, want session %s at generation 0 past its first write", at, session)
	}
	if got := turn.At().Sequence; got != 2 {
		t.Errorf("the turn's stream is at place %d, want 2 after the reservation", got)
	}
	if owner, err := g.store.Workers().ExecutionSession(ctx, at.Execution); err != nil || owner != session {
		t.Errorf("the subagent's execution is on session %q (%v), want %s", owner, err, session)
	}
	read, err := g.store.Get(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if read.GetRelation() != sessions.RelationSubagent || read.GetParentId() != g.id || read.GetSource() != sessions.SourceSubagent ||
		read.GetProfile() != claim.Profile {
		t.Errorf("the subagent's session is %s from %s on %s in %s, want a subagent of %s on %s in %s", read.GetRelation(), read.GetParentId(),
			read.GetSource(), read.GetProfile(), g.id, sessions.SourceSubagent, claim.Profile)
	}
	if read.GetSubagentId() != claim.Subagent || read.GetTranscriptPath() != claim.Transcript || read.GetDirectory() != claim.Directory ||
		read.GetProvider() != claim.Provider || read.GetAccount() != claim.Account {
		t.Errorf("the subagent's session keeps %s, %s, %s, %s, %s, want the facts of its claim %+v", read.GetSubagentId(), read.GetTranscriptPath(),
			read.GetDirectory(), read.GetProvider(), read.GetAccount(), claim)
	}
	if read.GetModel() != subagentModel {
		t.Errorf("the subagent's session starts on %q, want the model of its route %s", read.GetModel(), subagentModel)
	}
	var kept map[string]any
	if err := json.Unmarshal([]byte(read.GetModelConfig()), &kept); err != nil {
		t.Fatalf("the subagent's settings are not JSON: %v", err)
	}
	if kept["_delegate_from"] != g.id {
		t.Errorf("the subagent's settings name %v as the session it was delegated from, want %s", kept["_delegate_from"], g.id)
	}
	if got := sessions.OverridesOf(read); got == nil || got.Base[agentconfig.MaxTurns] != float64(7) || !got.Fixed {
		t.Errorf("the subagent runs with the settings %+v, want those it was started with", got)
	}
	if seats, _ := kept[seatsKey].(map[string]any); seats["acme"] != "acct-1" {
		t.Errorf("the subagent's seats are %v, want acct-1 on acme", kept[seatsKey])
	}
}

// TestReservationsCountTheDurableRows checks the limits of upstream's child.reserve as the agent meets them: the live subagents of an
// execution and the depth come from the executions the store keeps, a refusal is a committed receipt the parent's stream moves past and a
// refusal in the delegation's words here, and a subagent whose execution ended no longer counts
func TestReservationsCountTheDurableRows(t *testing.T) {
	g := ledgered(t, false)
	ctx := t.Context()
	turn := turnStream(t, g)
	claim := subagentClaim(t, g, g.id, "sa-0-c3d4", 1, 2)
	_, first, err := g.a.reserveChild(ctx, g.store, turn, claim, "", subagentSettings())
	if err != nil {
		t.Fatalf("the first subagent was not reserved: %v", err)
	}
	_, _, err = g.a.reserveChild(ctx, g.store, turn, claim, "", subagentSettings())
	refused, ok := errors.AsType[*refusedChild](err)
	if !ok || refused.reason != childRefusal(workers.RefusedCapacity, 0, claim) || !strings.Contains(refused.reason, "already runs 1 subagent") {
		t.Fatalf("a second subagent while the first runs answered %v, want the refusal of the limit on live subagents", err)
	}
	if got := turn.At().Sequence; got != 3 {
		t.Errorf("the turn's stream is at place %d after a refused reservation, want 3: a refusal is a receipt", got)
	}
	(&child{a: g.a, stream: first}).closeExecution()
	if !executionEnded(t, first) {
		t.Fatal("the first subagent's execution did not end with the subagent")
	}
	_, second, err := g.a.reserveChild(ctx, g.store, turn, claim, "", subagentSettings())
	if err != nil {
		t.Fatalf("a subagent after the first ended was not reserved: %v", err)
	}
	below := second.At()
	deep := subagentClaim(t, g, below.Session, "sa-0-e5f6", 2, 1)
	_, _, err = g.a.reserveChild(ctx, g.store, second, deep, "", subagentSettings())
	if refused, ok := errors.AsType[*refusedChild](err); !ok || refused.reason != depthRefusal(1, 1) {
		t.Fatalf("a subagent two levels down under a depth of one answered %v, want the depth refusal", err)
	}
	deep.Depth = 2
	_, grandchild, err := g.a.reserveChild(ctx, g.store, second, deep, "", subagentSettings())
	if err != nil {
		t.Fatalf("a subagent two levels down under a depth of two was not reserved: %v", err)
	}
	low, high := workers.Descendants(below.Execution)
	if at := grandchild.At().Execution; at < low || at >= high || workers.Depth(at) != 2 {
		t.Errorf("the subagent of the subagent runs as %s, want a reservation below %s", at, below.Execution)
	}
	if levels := (&run{child: &child{stream: second}}).levels(); levels != 1 {
		t.Errorf("the run of the subagent is %d levels down, want 1 as its execution counts", levels)
	}
	if got := childRefusal("queue_full", 0, claim); got != "The session store refused to start the subagent (queue_full)." {
		t.Errorf("a refusal with another code reads %q", got)
	}
}

// TestClosingSessionStartsNoSubagents checks the refusal of a session that is closing, upstream's runtime_draining: a subagent of a call
// that stays in the turn is refused by a committed reservation, and one that goes to the background is refused before anything is made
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
	// A run this process does not hold is a session it let go
	gone := &run{child: &child{stream: turn}}
	_, _, err = g.a.childExecution(ctx, &batch{a: g.a, parent: gone}, claim, subagentModel, settings, string(recorded))
	if refused, ok := errors.AsType[*refusedChild](err); !ok || refused.reason != closingChild {
		t.Fatalf("a subagent of a closing session in the turn answered %v, want the closing refusal", err)
	}
	if got := turn.At().Sequence; got != 2 {
		t.Errorf("the stream is at place %d after the refusal, want 2: the refusal is a receipt", got)
	}
	background := &batch{a: g.a, parent: &run{}, detached: true}
	_, _, err = g.a.childExecution(ctx, background, claim, subagentModel, settings, string(recorded))
	if refused, ok := errors.AsType[*refusedChild](err); !ok || refused.reason != closingChild {
		t.Fatalf("a background subagent of a closing session answered %v, want the closing refusal", err)
	}
}

// TestBackgroundSubagentOutlivesTheTurn checks the execution of a subagent that runs in the background: its own, one reservation below the
// turn that dispatched it but outside that turn's reservations, so the end of the turn ends the turn's reserved subagents and leaves it
// running, and it ends when the subagent finishes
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
		t.Fatalf("the background subagent was not registered: %v", err)
	}
	id := background.At().Execution
	low, high := workers.Descendants(root)
	if !strings.HasPrefix(id, root+unitSeparator+"deleg_ab12"+workers.ChildSeparator) || workers.Depth(id) != 1 || id >= low && id < high {
		t.Errorf("the background subagent runs as %s, want an execution of its own one reservation below %s and outside its reservations", id,
			root)
	}
	read, err := g.store.Get(ctx, session)
	if err != nil {
		t.Fatal(err)
	}
	if read.GetRelation() != sessions.RelationSubagent || read.GetParentId() != g.id || read.GetSubagentId() != claim.Subagent ||
		read.GetModel() != subagentModel || sessions.OverridesOf(read) == nil {
		t.Errorf("the background subagent's session is %+v, want a subagent of %s on %s with its settings", read, g.id, subagentModel)
	}
	_, reserved, err := g.a.reserveChild(ctx, g.store, turn, subagentClaim(t, g, g.id, "sa-1-e1f2", 2, 1), "", subagentSettings())
	if err != nil {
		t.Fatalf("the subagent in the turn was not reserved: %v", err)
	}
	if err := workers.Finish(ctx, turn); err != nil {
		t.Fatalf("the turn did not end: %v", err)
	}
	if !executionEnded(t, reserved) {
		t.Error("the subagent the turn reserved runs on after the turn ended")
	}
	if executionEnded(t, background) {
		t.Fatal("the background subagent ended with the turn that dispatched it")
	}
	(&child{a: g.a, stream: background}).closeExecution()
	if !executionEnded(t, background) {
		t.Error("the background subagent's execution did not end with the subagent")
	}
}

// TestTreeLimitsComeFromTheTopOfTheTree checks that the limits a spawn tree runs under are those of the session at its top, as upstream
// reads them from the root conversation and never from the asking worker: a subagent whose own settings allow more keeps to them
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
		t.Errorf("the top of the tree runs under %+v, want %+v", got, want)
	}
	if got := a.limitOf(below); got != want {
		t.Errorf("a subagent runs under %+v, want the limits of the top of its tree %+v", got, want)
	}
	if levels := top.levels(); levels != 0 {
		t.Errorf("a session's own agent is %d levels down, want 0", levels)
	}
}
