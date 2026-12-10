package server

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/promptcache"
	"github.com/nickheyer/icebath/v2/internal/provider"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// edgeHistory returns a transcript of a question with two pictures and its reply, the handoff of a summary an earlier compaction left with
// one picture and the reply after it, and a new question with one picture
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

// What the cache edge reads of the session is priced at the image price the route learned: the rough size of the session now, and, for an
// engine that made no compaction here, the size the newest compaction left read from the transcript through its summary with the growth
// floor after it, each moving by its own pictures times the difference once the price is learned, so no growth is read that is only a
// change of the price and none is hidden by one. A baseline the engine reports is its own, already at the live price (owner's item 4:
// cache-edge sizing and baselines; upstream _rough_tokens and _compaction_baseline, agent/prompt_cache_lifecycle/edge.py:73-106, through
// the one estimator that prices images at the learned price)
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
		t.Errorf("at 4000 tokens an image the cache edge reads the session as %d tokens, %d at the default price, not %d", dear.Rough,
			flat.Rough, want)
	}
	if want := contexts.Estimate(messages[:3], 4000, nil) + 3000; dear.Baseline != want || dear.Baseline-flat.Baseline != 3*(4000-provider.ImageTokens) {
		t.Errorf("at 4000 tokens an image the cache edge reads the last compaction as leaving %d tokens, %d at the default price, not %d",
			dear.Baseline, flat.Baseline, want)
	}
	if dear.Context != 90_000 || dear.Threshold != 100_000 || dear.Floor != 3000 || dear.Blocked != "" {
		t.Errorf("the cache edge read the engine's figures as %+v", dear)
	}

	o.engine.report(contexts.Status{Threshold: 100_000, LastPrompt: 90_000, Floor: 3000, Baseline: 7000})
	if own := o.a.cacheSize(o.r); own.Baseline != 7000 || own.Rough != dear.Rough {
		t.Errorf("with the engine's own baseline of 7000 the cache edge reads %d after the compaction and %d now", own.Baseline, own.Rough)
	}
}

// A compaction at the cache edge is asked for at the session's size priced at the learned price, and the compressor the session keeps is
// told the size it left with its pictures and that price, so it reprices it when the price moves on (owner's item 4: edgeCompact's sizes;
// upstream the cache-edge compaction runs the normal pipeline, whose every estimate prices images at the learned price)
func TestACompactionAtTheCacheEdgeIsSizedAtTheLearnedPrice(t *testing.T) {
	t.Parallel()
	o := newOccupancyRig(t)
	if err := o.store.Append(t.Context(), o.id, edgeHistory()...); err != nil {
		t.Fatal(err)
	}
	o.learn(t, 4000)
	o.step(t)
	history := o.history(t)
	left := []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "Summary: the migration keeps timing out; the newest failure is shown.", 1),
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
		t.Fatalf("the compaction at the cache edge was asked for at %v tokens, not once at the session's %d at 4000 an image", asked, want)
	}
	size := contexts.Sized{Tokens: contexts.Estimate(left, 4000, nil), Pictures: 1, Image: 4000}
	outcomes := o.engine.outcomes()
	if len(outcomes) != 2 || outcomes[0] != (contexts.Outcome{Stored: true, Size: size}) ||
		outcomes[1] != (contexts.Outcome{Stored: true, Size: size, Elsewhere: true}) {
		t.Errorf("the compaction at the cache edge was settled as %+v, not stored with %+v by its engine and then told to the session's", outcomes,
			size)
	}
}
