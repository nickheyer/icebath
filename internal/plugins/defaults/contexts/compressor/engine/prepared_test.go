package engine

import (
	"context"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// A summary prepared in the background ahead of the next compaction runs on the context it is handed, the agent's, and ends when that
// ends: a pass whose summarising model never answers stops once the agent closes, lets go of its slot and leaves nothing prepared (RV4
// fault 15: the prepared pass no longer outlives the agent's shutdown on a context cut loose from it; RULES 2.3, no goroutine without
// cancellation and clean teardown)
func TestAPreparedSummaryEndsWithTheAgentsContext(t *testing.T) {
	t.Parallel()
	settings := compressorSettings(t, map[string]any{contextsconfig.PrepareAhead: true})
	wire := newHeldWire(lockSummary)
	t.Cleanup(wire.free)
	env := &contexts.Env{Config: settings, Session: "s1", Store: newGuardStore(), Aux: auxOn(settings, wire), Route: provider.Route{
		Provider: "acme", Model: "big-1"}, Window: 200_000}
	engine := newCompressor()
	engine.Bind(env)
	// The provider's count puts the session right at its trigger, where a summary is prepared ahead
	engine.Observe(&provider.Usage{Input: int64(engine.Status().Threshold)})
	agent, closed := context.WithCancel(t.Context())
	defer closed()
	engine.Prepare(agent, env, microTranscript(), "turn")
	held := engine.(*compressor)
	held.mu.Lock()
	state := held.prepared
	held.mu.Unlock()
	if state == nil {
		t.Fatal("the engine keeps no summaries prepared ahead with Prepare ahead on")
	}
	state.mu.Lock()
	running := state.pending
	state.mu.Unlock()
	if running == nil {
		t.Fatal("no summary was prepared in the background for a session at its trigger")
	}
	wire.asked(t)
	closed()
	select {
	case <-running.done:
	case <-time.After(lockWait):
		t.Fatal("the summary prepared in the background ran on after the agent's context ended")
	}
	state.mu.Lock()
	entry, pending := state.entry, state.pending
	state.mu.Unlock()
	if entry != nil || pending != nil {
		t.Errorf("a pass the agent's end stopped left %v prepared and %v running", entry, pending)
	}
	// The pass lets go of its slot right after it ended, so every slot is taken at once from then on
	deadline := time.After(lockWait)
	for i := range preparedPasses {
		select {
		case held.slots <- struct{}{}:
		case <-deadline:
			t.Fatalf("%d slots of the passes prepared in the background stayed taken after the pass ended", preparedPasses-i)
		}
	}
	for range preparedPasses {
		<-held.slots
	}
}
