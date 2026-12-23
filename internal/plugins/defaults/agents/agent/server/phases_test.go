package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	"github.com/lotekrelay/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// pruneStore stubs RewritePruned and Compact for testing in-place vs full-rewrite storage.
type pruneStore struct {
	sessions.Store
	refused, stale error
	rewritten      [][]sessions.PrunedChange
	patches        []map[string]any
	compacted      [][]*sessionsv1.Message
}

func (p *pruneStore) RewritePruned(_ context.Context, _ string, changes []sessions.PrunedChange, patch map[string]any) (int, error) {
	if p.refused != nil {
		return 0, p.refused
	}
	p.rewritten = append(p.rewritten, changes)
	p.patches = append(p.patches, patch)
	return len(changes), nil
}

func (p *pruneStore) Compact(_ context.Context, _ string, _, _ int64, list, _ []*sessionsv1.Message, patch map[string]any) error {
	if p.stale != nil {
		return p.stale
	}
	p.compacted = append(p.compacted, list)
	p.patches = append(p.patches, patch)
	return nil
}

// runway returns the sample settings patch stored alongside pruned messages.
func runway() map[string]any {
	return map[string]any{"_proactive_prune_rearm_tokens": 9}
}

// prunedTurn returns a sample turn and its pruned message list.
func prunedTurn() (history, pruned []*sessionsv1.Message) {
	history = []*sessionsv1.Message{
		{Id: 1, Role: sessionsv1.Role_ROLE_USER, Text: "run it", Version: "v1"},
		{Id: 2, Role: sessionsv1.Role_ROLE_ASSISTANT, ToolCalls: []*sessionsv1.ToolCall{{Id: "call-1", Name: "terminal", Arguments: "{}"}}, Version: "v2"},
		{Id: 3, Role: sessionsv1.Role_ROLE_TOOL, Text: "long output", ToolCallId: "call-1", ToolName: "terminal", Version: "v3"},
	}
	pruned = slices.Clone(history)
	pruned[2] = contexts.Rewritten(history[2], "[terminal] ran `ls` -> exit 0, 1 lines output")
	return history, pruned
}

// Verify that storePruned rewrites modified messages in place, falls back to full rewrite when unresolved, and skips stale or errored writes.
func TestStorePrunedRewritesInPlaceAndFallsBack(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1"}
	a := newTestAgent(t, nil, nil)

	history, pruned := prunedTurn()
	inPlace := &pruneStore{}
	stored, kept, err := a.storePruned(ctx, runFor("s1"), inPlace, env, history, pruned, 7, runway())
	if err != nil || !stored || !kept {
		t.Fatalf("in-place prune: stored=%v kept=%v err=%v", stored, kept, err)
	}
	if len(inPlace.compacted) != 0 || len(inPlace.rewritten) != 1 || len(inPlace.rewritten[0]) != 1 {
		t.Fatalf("in-place prune rewrote %d times and compacted %d times", len(inPlace.rewritten), len(inPlace.compacted))
	}
	change := inPlace.rewritten[0][0]
	if change.Original != history[2] || change.Before != history[2] || change.Replacement != pruned[2] {
		t.Errorf("unexpected pruned change: %v", change)
	}
	if len(inPlace.patches) != 1 || !maps.Equal(inPlace.patches[0], runway()) {
		t.Errorf("in-place prune patches = %v", inPlace.patches)
	}

	unresolved := &pruneStore{refused: fault.PruneRowUnresolved("s1")}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), unresolved, env, history, pruned, 7, runway()); err != nil || !stored || !kept {
		t.Fatalf("unresolved fallback prune: stored=%v kept=%v err=%v", stored, kept, err)
	}
	if len(unresolved.compacted) != 1 || !same(unresolved.compacted[0], storable(history, pruned, true)) {
		t.Errorf("unresolved fallback compacted = %v", unresolved.compacted)
	}
	if len(unresolved.patches) != 1 || !maps.Equal(unresolved.patches[0], runway()) {
		t.Errorf("unresolved fallback patches = %v", unresolved.patches)
	}

	stale := &pruneStore{refused: fault.PruneRowStale("s1")}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), stale, env, history, pruned, 7, runway()); err != nil || stored || kept {
		t.Fatalf("stale row prune: stored=%v kept=%v err=%v", stored, kept, err)
	}
	if len(stale.compacted) != 0 {
		t.Error("stale row prune unexpectedly fell back to full rewrite")
	}

	failed := &pruneStore{refused: sessions.ErrNotOwned}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), failed, env, history, pruned, 7, runway()); !errors.Is(err, sessions.ErrNotOwned) ||
		stored || kept {
		t.Fatalf("errored prune: stored=%v kept=%v err=%v", stored, kept, err)
	}
	if len(failed.compacted) != 0 {
		t.Error("errored prune unexpectedly fell back to full rewrite")
	}

	moved := &pruneStore{refused: fault.PruneRowUnresolved("s1"), stale: sessions.ErrStale}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), moved, env, history, pruned, 7, runway()); err != nil || stored || kept {
		t.Fatalf("stale full rewrite: stored=%v kept=%v err=%v", stored, kept, err)
	}
}

// Verify that prunedChanges requires matching lengths and stored IDs, falling back to full rewrite otherwise.
func TestStorePrunedTakesTheFullRewriteForAnotherShape(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1"}
	a := newTestAgent(t, nil, nil)
	history, pruned := prunedTurn()
	if changes, ok := prunedChanges(history, pruned); !ok || len(changes) != 1 || !proto.Equal(changes[0].Replacement, pruned[2]) {
		t.Fatalf("prunedChanges = (%v, %v), want 1 change", changes, ok)
	}
	unchanged, _ := prunedTurn()
	if changes, ok := prunedChanges(unchanged, unchanged); !ok || len(changes) != 0 {
		t.Errorf("unchanged prunedChanges = (%v, %v), want empty", changes, ok)
	}

	reordered := slices.Clone(pruned)
	reordered[1], reordered[2] = reordered[2], reordered[1]
	shorter := pruned[:2]
	unstored, _ := prunedTurn()
	unstored[0] = proto.Clone(unstored[0]).(*sessionsv1.Message)
	unstored[0].Id = 0
	for label, list := range map[string][2][]*sessionsv1.Message{
		"reordered":  {history, reordered},
		"shorter":    {history, shorter},
		"not stored": {unstored, pruned},
	} {
		if _, ok := prunedChanges(list[0], list[1]); ok {
			t.Errorf("%s list unexpectedly qualified for in-place rewrite", label)
		}
		store := &pruneStore{}
		if stored, kept, err := a.storePruned(ctx, runFor("s1"), store, env, list[0], list[1], 7, runway()); err != nil || !stored || !kept {
			t.Fatalf("%s list: stored=%v kept=%v err=%v", label, stored, kept, err)
		}
		if len(store.rewritten) != 0 || len(store.compacted) != 1 {
			t.Errorf("%s list: rewritten=%d compacted=%d, want 0 and 1", label, len(store.rewritten), len(store.compacted))
		}
	}
}
