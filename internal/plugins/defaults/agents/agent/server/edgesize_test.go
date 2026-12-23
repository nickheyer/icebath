package server

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/promptcache"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// edgeHistory builds a transcript with two user images, a compaction summary with one image, and a follow-up user message with one image.
func edgeHistory() []*sessionsv1.Message {
	handoff := shown(sessionsv1.Role_ROLE_USER, "Summary of the earlier talk: the deploy failed twice on the same migration.", 1)
	handoff.Summary = true
	return []*sessionsv1.Message{
		shown(sessionsv1.Role_ROLE_USER, "What do these two screenshots show?", 2),
		shown(sessionsv1.Role_ROLE_ASSISTANT, strings.Repeat("Both show the migration timing out. ", 8), 0),
		handoff,
		shown(sessionsv1.Role_ROLE_ASSISTANT, strings.Repeat("I will rerun the migration with a longer lock wait. ", 6), 0),
		shown(sessionsv1.Role_ROLE_USER, "It failed again, see this.", 1),
	}
}

// TestTheCacheEdgeReadsTheSessionAtTheLearnedPrice verifies that cacheSize prices images at the learned token cost for both Rough and
// Baseline (computed from the summary slice plus growth floor when no engine baseline is set).
func TestTheCacheEdgeReadsTheSessionAtTheLearnedPrice(t *testing.T) {
	t.Parallel()
	o := newOccupancyRig(t)
	if err := o.store.Append(t.Context(), o.id, edgeHistory()...); err != nil {
		t.Fatal(err)
	}
	o.step(t)
	o.engine.report(contexts.Status{Threshold: 100_000, LastPrompt: 90_000, Floor: 3000})
	flat := o.a.cacheSize(o.r)

	o.learn(t, 4000)
	o.r.begin()
	o.step(t)
	dear := o.a.cacheSize(o.r)
	messages := sent(o.history(t))
	if want := contexts.Estimate(messages, 4000, nil); dear.Rough != want || dear.Rough-flat.Rough != 4*(4000-provider.ImageTokens) {
		t.Errorf("cacheSize.Rough at 4000/image = %d (flat=%d), want %d", dear.Rough, flat.Rough, want)
	}
	if want := contexts.Estimate(messages[:3], 4000, nil) + 3000; dear.Baseline != want || dear.Baseline-flat.Baseline != 3*(4000-provider.ImageTokens) {
		t.Errorf("cacheSize.Baseline at 4000/image = %d (flat=%d), want %d", dear.Baseline, flat.Baseline, want)
	}
	if dear.Context != 90_000 || dear.Threshold != 100_000 || dear.Floor != 3000 || dear.Blocked != "" {
		t.Errorf("cacheSize engine fields = %+v", dear)
	}

	o.engine.report(contexts.Status{Threshold: 100_000, LastPrompt: 90_000, Floor: 3000, Baseline: 7000})
	if own := o.a.cacheSize(o.r); own.Baseline != 7000 || own.Rough != dear.Rough {
		t.Errorf("cacheSize with engine baseline 7000: Baseline=%d Rough=%d, want 7000 and %d", own.Baseline, own.Rough, dear.Rough)
	}
}

// TestACompactionAtTheCacheEdgeIsSizedAtTheLearnedPrice verifies that cacheEdge passes the learned image price to the compressor and
// records the sized outcome on both engines.
func TestACompactionAtTheCacheEdgeIsSizedAtTheLearnedPrice(t *testing.T) {
	t.Parallel()
	o := newOccupancyRig(t)
	if err := o.store.Append(t.Context(), o.id, edgeHistory()...); err != nil {
		t.Fatal(err)
	}
	o.learn(t, 4000)
	o.step(t)
	history := o.history(t)
	left := []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "Summary: the migration keeps timing out, and the newest failure is shown.", 1),
		shown(sessionsv1.Role_ROLE_ASSISTANT, "I will look at the lock wait next.", 0)}
	var mu sync.Mutex
	var asked []int
	o.engine.compress = func(_ context.Context, request *contexts.Request) (*contexts.Result, error) {
		mu.Lock()
		asked = append(asked, request.Tokens)
		mu.Unlock()
		return &contexts.Result{Messages: left}, nil
	}
	o.a.cacheEdge(o.r, promptcache.Compact)
	mu.Lock()
	defer mu.Unlock()
	if want := contexts.Estimate(sent(history), 4000, nil); len(asked) != 1 || asked[0] != want {
		t.Fatalf("compressor received token counts %v, want [%d]", asked, want)
	}
	size := contexts.Sized{Tokens: contexts.Estimate(left, 4000, nil), Pictures: 1, Image: 4000}
	outcomes := o.engine.outcomes()
	if len(outcomes) != 2 || outcomes[0] != (contexts.Outcome{Stored: true, Size: size}) ||
		outcomes[1] != (contexts.Outcome{Stored: true, Size: size, Elsewhere: true}) {
		t.Errorf("cacheEdge outcomes = %+v, want stored=%+v on both engines", outcomes, size)
	}
}
