package tools

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/memory"
)

// TestRepliesCarryTheStoreSizeAsNumbers verifies that a saved change and a refused one both report how many characters the store holds
// and may hold as numbers, beside the sentence the model reads, so a client never parses the percentage out of usage.
func TestRepliesCarryTheStoreSizeAsNumbers(t *testing.T) {
	saved := success(memory.Notes, memory.Result{Used: 120, Limit: 400, Added: []string{"entry-a"}})
	if saved["used"] != 120 || saved["limit"] != 400 || saved["usage"] != usage(120, 400) || !saved.OK() {
		t.Errorf("success() = %v, want used 120 of limit 400 beside usage", saved)
	}
	full := explain(&memory.Store{Dir: t.TempDir()}, memory.Notes, memory.Result{Problem: memory.Full, Used: 450, Limit: 400,
		Entries: []string{"entry-a"}})
	if full["used"] != 450 || full["limit"] != 400 || full.OK() || full["current_entries"] == nil {
		t.Errorf("explain(full) = %v, want the size the change would reach and the entries to free", full)
	}
}

// TestTheMemoryToolDeclaresEveryFieldItsResultHolds verifies that the JSON Schema for the memory tool's result lists every field a
// reply from success, explain, a staged change or a refusal can carry.
func TestTheMemoryToolDeclaresEveryFieldItsResultHolds(t *testing.T) {
	defs := (&notes{}).Tools()
	if len(defs) != 1 {
		t.Fatalf("Tools() = %d tools, want the memory tool", len(defs))
	}
	properties, _ := defs[0].Returns["properties"].(map[string]any)
	for _, field := range []string{"success", "target", "usage", "used", "limit", "message", "added", "removed", "patched", "staged",
		"pending_id", "error", "done", "current_entries", "closest_entries", "matches"} {
		if properties[field] == nil {
			t.Errorf("memory tool Returns lacks %s", field)
		}
	}
}
