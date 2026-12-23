package engine

import (
	"context"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// Verify that cancelling the agent context stops an in-flight background summary pass, clears prepared state, and releases its concurrency slot.
func TestAPreparedSummaryEndsWithTheAgentsContext(t *testing.T) {
	t.Parallel()
	settings := compressorSettings(t, map[string]any{contextsconfig.PrepareAhead: true})
	wire := newHeldWire(lockSummary)
	t.Cleanup(wire.free)
	env := &contexts.Env{Config: settings, Session: "s1", Store: newGuardStore(), Aux: auxOn(settings, wire), Route: provider.Route{
		Provider: "acme", Model: "big-1"}, Window: 200_000}
	engine := newCompressor()
	engine.Bind(env)
	// Trigger background preparation by reporting prompt usage at the threshold.
	engine.Observe(&provider.Usage{Input: int64(engine.Status().Threshold)})
	agent, closed := context.WithCancel(t.Context())
	defer closed()
	engine.Prepare(agent, env, microTranscript(), "turn")
	held := engine.(*compressor)
	held.mu.Lock()
	state := held.prepared
	held.mu.Unlock()
	if state == nil {
		t.Fatal("preparedState is nil with PrepareAhead enabled")
	}
	state.mu.Lock()
	running := state.pending
	state.mu.Unlock()
	if running == nil {
		t.Fatal("background prepare pass was not started at threshold")
	}
	wire.asked(t)
	closed()
	select {
	case <-running.done:
	case <-time.After(lockWait):
		t.Fatal("background prepare pass did not stop after agent context cancellation")
	}
	state.mu.Lock()
	entry, pending := state.entry, state.pending
	state.mu.Unlock()
	if entry != nil || pending != nil {
		t.Errorf("cancelled prepare pass left entry=%v pending=%v", entry, pending)
	}
	// Verify all concurrency slots are released immediately after pass cancellation.
	deadline := time.After(lockWait)
	for i := range preparedPasses {
		select {
		case held.slots <- struct{}{}:
		case <-deadline:
			t.Fatalf("%d background prepare slots remained leaked after pass stopped", preparedPasses-i)
		}
	}
	for range preparedPasses {
		<-held.slots
	}
}
