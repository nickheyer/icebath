package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// settingsStore records model config patches applied via PatchAtTip.
type settingsStore struct {
	sessions.Store
	written []map[string]any
}

func (s *settingsStore) PatchAtTip(_ context.Context, id string, patch map[string]any) (string, error) {
	s.written = append(s.written, patch)
	return id, nil
}

// pruning returns a compressor for session s1 configured to prune tool outputs past 50,000 tokens, protecting the last 2 messages.
func pruning(store sessions.Store) *compressor {
	return &compressor{s: settings{pruneTokens: 50_000, protectLast: 2, pruneMinChars: 200, pruneMinReclaim: 100}, store: store, session: "s1"}
}

// buildRound creates two long terminal call/result rounds followed by an assistant reply and user message.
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

// runwayAfter calculates the expected pruneRearm threshold after pruning before to after.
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

// Verify that Prune returns the rearm patch to the commit writer and advances pruneRearm only after Pruned(true, ...) commits.
func TestPruneHandsTheRunwayToTheWriteThatStoresIt(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	history := buildRound()

	store := &settingsStore{}
	c := pruning(store)
	pruned, count, patch := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 2 || len(pruned) != len(history) || contexts.Text(pruned[2]) == contexts.Text(history[2]) ||
		contexts.Text(pruned[4]) == contexts.Text(history[4]) {
		t.Fatalf("prune cut %d results -> %v", count, pruned)
	}
	want := runwayAfter(c, history, pruned)
	if len(patch) != 2 || patch[pruneRearmKey] != want || patch[pruneCreditKey] != (contexts.Sized{}) {
		t.Fatalf("prune patch = %v, want rearm=%v", patch, want)
	}
	if c.pruneRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("prune advanced pruneRearm=%v or wrote settings=%v before commit", c.pruneRearm, store.written)
	}

	c.Pruned(false, false)
	if c.pruneRearm != (contexts.Sized{}) || c.pendingRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("uncommitted Pruned modified pruneRearm=%v pendingRearm=%v written=%v", c.pruneRearm, c.pendingRearm, store.written)
	}
	// Re-pruning after an uncommitted prune archives fresh copies and computes the same rearm.
	pruned, count, patch = c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if want = runwayAfter(c, history, pruned); count != 2 || patch[pruneRearmKey] != want {
		t.Fatalf("retry prune cut %d results with patch=%v", count, patch)
	}

	c.Pruned(true, true)
	if c.pruneRearm != want || c.pendingRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("committed-with-patch Pruned left pruneRearm=%v pendingRearm=%v written=%v", c.pruneRearm, c.pendingRearm,
			store.written)
	}
	again, count, patch := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 0 || patch != nil || len(again) != len(history) || again[2] != history[2] {
		t.Errorf("prune before rearm threshold cut %d results with patch=%v", count, patch)
	}
	c.Pruned(true, false)
	if c.pruneRearm != want || len(store.written) != 0 {
		t.Errorf("no-op Pruned modified pruneRearm=%v written=%v", c.pruneRearm, store.written)
	}

	rewritten := &settingsStore{}
	full := pruning(rewritten)
	pruned, count, _ = full.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1})
	if count != 2 {
		t.Fatalf("prune cut %d results, want 2", count)
	}
	want = runwayAfter(full, history, pruned)
	full.Pruned(true, false)
	if full.pruneRearm != want || len(rewritten.written) != 1 || rewritten.written[0][pruneRearmKey] != want ||
		rewritten.written[0][pruneCreditKey] != nil && rewritten.written[0][pruneCreditKey] != (contexts.Sized{}) {
		t.Errorf("Pruned without config patch left pruneRearm=%v written=%v", full.pruneRearm, rewritten.written)
	}
}

// Verify that a prune below pruneTokens or pruneMinReclaim makes no changes and queues no pendingRearm.
func TestPruneBelowTheTrimSizeLeavesNothingWaiting(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	history := buildRound()
	store := &settingsStore{}
	c := pruning(store)
	if got, count, patch := c.Prune(ctx, env, history, 40_000, contexts.Pruning{TurnStart: -1}); count != 0 || patch != nil || got[2] != history[2] ||
		c.pendingRearm != (contexts.Sized{}) {
		t.Errorf("below-threshold prune cut %d results patch=%v pendingRearm=%v", count, patch, c.pendingRearm)
	}
	c.s.pruneMinReclaim = 1_000_000
	if _, count, patch := c.Prune(ctx, env, history, 60_000, contexts.Pruning{TurnStart: -1}); count != 0 || patch != nil ||
		c.pendingRearm != (contexts.Sized{}) {
		t.Errorf("below-reclaim prune cut %d results patch=%v pendingRearm=%v", count, patch, c.pendingRearm)
	}
	c.Pruned(true, false)
	if c.pruneRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("Pruned after skipped prune set pruneRearm=%v written=%v", c.pruneRearm, store.written)
	}
}

// Verify that End clears any pendingRearm so a subsequent Pruned call is ignored.
func TestEndDropsTheWaitingRunway(t *testing.T) {
	store := &settingsStore{}
	c := pruning(store)
	env := &contexts.Env{Session: "s1", Config: config.New(t.TempDir()).In("default")}
	if _, count, _ := c.Prune(t.Context(), env, buildRound(), 60_000, contexts.Pruning{TurnStart: -1}); count != 2 ||
		c.pendingRearm == (contexts.Sized{}) {
		t.Fatalf("prune cut %d results with pendingRearm=%v", count, c.pendingRearm)
	}
	c.End(nil)
	c.Pruned(true, false)
	if c.pruneRearm != (contexts.Sized{}) || c.pendingRearm != (contexts.Sized{}) || len(store.written) != 0 {
		t.Errorf("Pruned after End left pruneRearm=%v pendingRearm=%v written=%v", c.pruneRearm, c.pendingRearm,
			store.written)
	}
}
