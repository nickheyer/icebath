package server

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	"github.com/nickheyer/icebath/v2/internal/sessions/fault"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// pruneStore is a store that keeps the prune commits it is given, with the settings patch each of them stored. RewritePruned
// fails with refused when that is set, and Compact with stale when that is set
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

// runway is the settings patch a prune hands the agent to store with the messages it shortened
func runway() map[string]any {
	return map[string]any{"_proactive_prune_rearm_tokens": 9}
}

// prunedTurn returns a stored turn with a long tool result, and the list a prune makes of it: the result cut to a line for the model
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

// A prune is stored by rewriting the messages it changed where they are stored, with the settings patch of the prune in the same write. A
// change the store can't name exactly falls back to the full rewrite of the pruned list, which stores the patch in its write too, and a change another
// writer moved past skips the pass with nothing stored, as does a full rewrite that finds the transcript changed in place (upstream
// _rewrite_pruned_rows_in_place and its caller)
func TestStorePrunedRewritesInPlaceAndFallsBack(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1"}
	a := &Agent{}

	history, pruned := prunedTurn()
	inPlace := &pruneStore{}
	stored, kept, err := a.storePruned(ctx, runFor("s1"), inPlace, env, history, pruned, 7, runway())
	if err != nil || !stored || !kept {
		t.Fatalf("an in-place prune stored %v with its patch kept %v (%v)", stored, kept, err)
	}
	if len(inPlace.compacted) != 0 || len(inPlace.rewritten) != 1 || len(inPlace.rewritten[0]) != 1 {
		t.Fatalf("an in-place prune rewrote %d times and compacted %d times", len(inPlace.rewritten), len(inPlace.compacted))
	}
	change := inPlace.rewritten[0][0]
	if change.Original != history[2] || change.Before != history[2] || change.Replacement != pruned[2] {
		t.Errorf("the change of the pruned result is %v", change)
	}
	if len(inPlace.patches) != 1 || !maps.Equal(inPlace.patches[0], runway()) {
		t.Errorf("an in-place prune stored the patches %v", inPlace.patches)
	}

	unresolved := &pruneStore{refused: fault.PruneRowUnresolved("s1")}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), unresolved, env, history, pruned, 7, runway()); err != nil || !stored || !kept {
		t.Fatalf("a prune the store could not name stored %v with its patch kept %v (%v)", stored, kept, err)
	}
	if len(unresolved.compacted) != 1 || !same(unresolved.compacted[0], storable(history, pruned, true)) {
		t.Errorf("a prune the store could not name compacted %v", unresolved.compacted)
	}
	if len(unresolved.patches) != 1 || !maps.Equal(unresolved.patches[0], runway()) {
		t.Errorf("a prune the store could not name stored the patches %v", unresolved.patches)
	}

	stale := &pruneStore{refused: fault.PruneRowStale("s1")}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), stale, env, history, pruned, 7, runway()); err != nil || stored || kept {
		t.Fatalf("a prune of a changed row stored %v with its patch kept %v (%v)", stored, kept, err)
	}
	if len(stale.compacted) != 0 {
		t.Error("a prune of a row another writer changed fell back to the full rewrite")
	}

	failed := &pruneStore{refused: sessions.ErrNotOwned}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), failed, env, history, pruned, 7, runway()); !errors.Is(err, sessions.ErrNotOwned) ||
		stored || kept {
		t.Fatalf("a prune the store refused for another reason stored %v with its patch kept %v (%v)", stored, kept, err)
	}
	if len(failed.compacted) != 0 {
		t.Error("a prune the store refused for another reason fell back to the full rewrite")
	}

	moved := &pruneStore{refused: fault.PruneRowUnresolved("s1"), stale: sessions.ErrStale}
	if stored, kept, err := a.storePruned(ctx, runFor("s1"), moved, env, history, pruned, 7, runway()); err != nil || stored || kept {
		t.Fatalf("a full rewrite of a transcript changed in place stored %v with its patch kept %v (%v)", stored, kept, err)
	}
}

// The changes of a prune are rewritten in place only while the pruned list holds one message for each stored message read, in the same
// order. A reordered list, a list of another length and a message read without its id go through the full rewrite
func TestStorePrunedTakesTheFullRewriteForAnotherShape(t *testing.T) {
	ctx := t.Context()
	env := &contexts.Env{Session: "s1"}
	a := &Agent{}
	history, pruned := prunedTurn()
	if changes, ok := prunedChanges(history, pruned); !ok || len(changes) != 1 || !proto.Equal(changes[0].Replacement, pruned[2]) {
		t.Fatalf("a prune of one result gave the changes %v (%v)", changes, ok)
	}
	unchanged, _ := prunedTurn()
	if changes, ok := prunedChanges(unchanged, unchanged); !ok || len(changes) != 0 {
		t.Errorf("an unchanged list gave the changes %v (%v)", changes, ok)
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
			t.Errorf("a %s list was rewritten in place", label)
		}
		store := &pruneStore{}
		if stored, kept, err := a.storePruned(ctx, runFor("s1"), store, env, list[0], list[1], 7, runway()); err != nil || !stored || !kept {
			t.Fatalf("a %s list stored %v with its patch kept %v (%v)", label, stored, kept, err)
		}
		if len(store.rewritten) != 0 || len(store.compacted) != 1 {
			t.Errorf("a %s list rewrote %d times and compacted %d times", label, len(store.rewritten), len(store.compacted))
		}
	}
}
