package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// settingsStore is a store that keeps each change of the session's model settings it is given
type settingsStore struct {
	sessions.Store
	written []map[string]any
}

func (s *settingsStore) PatchAtTip(_ context.Context, id string, patch map[string]any) (string, error) {
	s.written = append(s.written, patch)
	return id, nil
}

// pruning returns a compressor of the session s1 that trims old tool output once the session passes 50,000 tokens, the last two messages
// kept whole
func pruning(store sessions.Store) *compressor {
	return &compressor{s: settings{pruneTokens: 50_000, protectLast: 2, pruneMinChars: 200, pruneMinReclaim: 100}, store: store, session: "s1"}
}

// buildRound returns two stored rounds of long command output, the reply after them and the user's next message
func buildRound() []*sessionsv1.Message {
	output := strings.Repeat("a line of build output\n", 400)
	return []*sessionsv1.Message{
		userMessage(1, "u1", "build it"),
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal",
			Arguments: `{"command":"make"}`}}},
		resultMessage(3, "call-1", output),
		{Id: 4, Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-2", Name: "terminal",
			Arguments: `{"command":"make test"}`}}},
		resultMessage(5, "call-2", output+"all tests passed\n"),
		{Id: 6, Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "Both ran."},
		userMessage(7, "u7", "thanks"),
	}
}

// runwayAfter returns the runway a prune from before to after moves to: the size it leaves, with room to grow by the largest of what it
// freed, the trim size and the least reclaim, with the pictures it priced and their price
func runwayAfter(c *compressor, before, after []*sessionsv1.Message) contexts.Sized {
	size := func(messages []*sessionsv1.Message) int {
		price, total := c.pricer(messages), 0
		for i := range messages {
			total += price(i)
		}
		return total
	}
	freed := size(before) - size(after)
	margin, pictures := max(freed, c.s.pruneTokens, c.s.pruneMinReclaim), contexts.Pictures(after)
	if margin == freed {
		pictures += contexts.Pictures(before) - contexts.Pictures(after)
	}
	return contexts.Sized{Tokens: size(after) + margin, Pictures: pictures, Image: c.imageTokens()}
}

// A prune over the trim size hands its runway to the write that stores its messages and leaves the stored settings alone. The runway moves
// only once the messages are stored: a prune that was not stored keeps it where it was, so the same prune cuts again, one stored with its
// settings moves it and writes nothing more, and one stored through the full rewrite moves it and writes it (upstream
// context_compressor_prune, the model_config_patch of the commit and the rearm moved after it)
func TestPruneHandsTheRunwayToTheWriteThatStoresIt(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	history := buildRound()

	store := &settingsStore{}
	c := pruning(store)
	pruned, count, patch := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 2 || len(pruned) != len(history) || contexts.Text(pruned[2]) == contexts.Text(history[2]) ||
		contexts.Text(pruned[4]) == contexts.Text(history[4]) {
		t.Fatalf("a prune over the trim size cut %d results to %v", count, pruned)
	}
	want := runwayAfter(c, history, pruned)
	if len(patch) != 2 || patch[pruneRearmKey] != want || patch[pruneCreditKey] != (contexts.Sized{}) {
		t.Fatalf("the prune gave the settings %v, not the runway %v", patch, want)
	}
	if c.pruneRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("the prune moved the runway to %v and wrote the settings %v before its messages were stored", c.pruneRearm, store.written)
	}

	c.Pruned(false, false)
	if c.pruneRearm != (contexts.Sized{}) || c.pendingRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("a prune that was not stored moved the runway to %v, left %v waiting and wrote %v", c.pruneRearm, c.pendingRearm, store.written)
	}
	// The same prune archives its originals again, under names of their own, so its runway is weighed on what it gave
	pruned, count, patch = c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if want = runwayAfter(c, history, pruned); count != 2 || patch[pruneRearmKey] != want {
		t.Fatalf("the prune after one that was not stored cut %d results with the settings %v", count, patch)
	}

	c.Pruned(true, true)
	if c.pruneRearm != want || c.pendingRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("a prune stored with its settings moved the runway to %v, left %v waiting and wrote %v", c.pruneRearm, c.pendingRearm,
			store.written)
	}
	again, count, patch := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 0 || patch != nil || len(again) != len(history) || again[2] != history[2] {
		t.Errorf("a prune before the session grew back by the runway cut %d results with the settings %v", count, patch)
	}
	c.Pruned(true, false)
	if c.pruneRearm != want || len(store.written) != 0 {
		t.Errorf("an outcome with no prune waiting moved the runway to %v and wrote %v", c.pruneRearm, store.written)
	}

	rewritten := &settingsStore{}
	full := pruning(rewritten)
	pruned, count, _ = full.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 2 {
		t.Fatalf("a prune over the trim size cut %d results", count)
	}
	want = runwayAfter(full, history, pruned)
	full.Pruned(true, false)
	if full.pruneRearm != want || len(rewritten.written) != 1 || rewritten.written[0][pruneRearmKey] != want ||
		rewritten.written[0][pruneCreditKey] != nil && rewritten.written[0][pruneCreditKey] != (contexts.Sized{}) {
		t.Errorf("a prune stored through the full rewrite moved the runway to %v and wrote %v", full.pruneRearm, rewritten.written)
	}
}

// A prune under the trim size, or one that frees less than the least reclaim, cuts nothing and leaves no runway waiting
func TestPruneBelowTheTrimSizeLeavesNothingWaiting(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	history := buildRound()
	store := &settingsStore{}
	c := pruning(store)
	if got, count, patch := c.Prune(ctx, env, history, 40_000, contexts.Pruning{TurnStart: -1}); count != 0 || patch != nil || got[2] != history[2] ||
		c.pendingRearm != (contexts.Sized{}) {
		t.Errorf("a prune under the trim size cut %d results with the settings %v and left %v waiting", count, patch, c.pendingRearm)
	}
	c.s.pruneMinReclaim = 1_000_000
	if _, count, patch := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1}); count != 0 || patch != nil ||
		c.pendingRearm != (contexts.Sized{}) {
		t.Errorf("a prune that frees too little cut %d results with the settings %v and left %v waiting", count, patch, c.pendingRearm)
	}
	c.Pruned(true, false)
	if c.pruneRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("an outcome with no prune waiting moved the runway to %v and wrote %v", c.pruneRearm, store.written)
	}
}

// The end of the session drops a runway a prune left waiting, so its outcome told later moves nothing
func TestEndDropsTheWaitingRunway(t *testing.T) {
	store := &settingsStore{}
	c := pruning(store)
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	if _, count, _ := c.Prune(t.Context(), env, buildRound(), 60_000, contexts.Pruning{TurnStart: -1}); count != 2 ||
		c.pendingRearm == (contexts.Sized{}) {
		t.Fatalf("a prune over the trim size cut %d results and left %v waiting", count, c.pendingRearm)
	}
	c.End(nil)
	c.Pruned(true, false)
	if c.pruneRearm != (contexts.Sized{}) || c.pendingRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("an outcome told after the session ended moved the runway to %v, left %v waiting and wrote %v", c.pruneRearm, c.pendingRearm,
			store.written)
	}
}
