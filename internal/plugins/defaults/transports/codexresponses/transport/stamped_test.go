package transport

import (
	"encoding/json"
	"slices"
	"testing"
)

// stampedItem builds an encrypted item stamped with issuer, model, and account.
func stampedItem(kind, blob, issuer, model, account string) map[string]any {
	item := map[string]any{"type": kind, "encrypted_content": blob, "_issuer_kind": issuer, "_issuer_model": model}
	if account != "" {
		item[issuerAccount] = account
	}
	return item
}

// keptBlobs extracts encrypted_content values from a marshaled carrier.
func keptBlobs(t *testing.T, raw []byte) []string {
	t.Helper()
	if raw == nil {
		return nil
	}
	var kept carried
	if err := json.Unmarshal(raw, &kept); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, item := range kept.Reasoning {
		blob, _ := item["encrypted_content"].(string)
		out = append(out, blob)
	}
	return out
}

// Verify that Shed removes older checkpoints only for matching issuer, model, and account.
func TestANewerCheckpointShedsOnlyItsOwnRoutes(t *testing.T) {
	t.Parallel()
	r := &registrant{}
	newer := keptText(t, carried{Reasoning: []map[string]any{stampedItem("compaction", "new", "acme-codex", "acme/fast-1", "acme/work")}})
	for _, c := range []struct {
		name    string
		kept    []map[string]any
		changed bool
		want    []string
	}{
		{"matching route", []map[string]any{stampedItem("compaction", "old", "acme-codex", "acme/fast-1", "acme/work"),
			stampedItem("reasoning", "thought", "acme-codex", "acme/fast-1", "acme/work")}, true, []string{"thought"}},
		{"different account", []map[string]any{stampedItem("compaction", "home", "acme-codex", "acme/fast-1", "acme/home")},
			false, []string{"home"}},
		{"different model", []map[string]any{stampedItem("compaction", "slow", "acme-codex", "acme/slow-2", "acme/work")},
			false, []string{"slow"}},
		{"different endpoint", []map[string]any{stampedItem("compaction", "elsewhere", "acme-relay", "acme/fast-1", "acme/work")},
			false, []string{"elsewhere"}},
		{"matching and different account", []map[string]any{stampedItem("compaction", "old", "acme-codex", "acme/fast-1", "acme/work"),
			stampedItem("compaction", "home", "acme-codex", "acme/fast-1", "acme/home")}, true, []string{"home"}},
		{"matching checkpoint only", []map[string]any{stampedItem("compaction", "old", "acme-codex", "acme/fast-1", "acme/work")},
			true, nil},
	} {
		raw := keptText(t, carried{Reasoning: c.kept})
		shed, changed := r.Shed(carrier, newer, raw)
		if changed != c.changed {
			t.Errorf("%s: Shed changed = %v, want %v", c.name, changed, c.changed)
		}
		if got := keptBlobs(t, shed); !slices.Equal(got, c.want) {
			t.Errorf("%s: kept blobs = %v, want %v", c.name, got, c.want)
		}
	}
}

// Verify that replayReasoning only replays encrypted items matching the current account or having no account stamp.
func TestABlobIsNeverReplayedToAnotherAccount(t *testing.T) {
	t.Parallel()
	rules := replayRules{issuer: "acme-codex", model: "acme/fast-1", account: "acme/work", encrypted: true, compaction: true}
	reasoning := []map[string]any{
		stampedItem("reasoning", "own", "acme-codex", "acme/fast-1", "acme/work"),
		stampedItem("reasoning", "other", "acme-codex", "acme/fast-1", "acme/home"),
		stampedItem("compaction", "other-checkpoint", "acme-codex", "acme/fast-1", "acme/home"),
		stampedItem("compaction", "own-checkpoint", "acme-codex", "acme/fast-1", "acme/work"),
		stampedItem("reasoning", "unnamed", "acme-codex", "acme/fast-1", ""),
	}
	var got []string
	for _, each := range replayReasoning(reasoning, map[string]bool{}, rules) {
		blob, _ := each.item["encrypted_content"].(string)
		got = append(got, blob)
		if _, stamped := each.item[issuerAccount]; stamped {
			t.Errorf("replayed item %v still contains account stamp", each.item)
		}
	}
	if want := []string{"own", "own-checkpoint", "unnamed"}; !slices.Equal(got, want) {
		t.Errorf("replayed blobs = %v, want %v", got, want)
	}
}
