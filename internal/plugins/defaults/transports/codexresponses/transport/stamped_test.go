package transport

import (
	"encoding/json"
	"slices"
	"testing"
)

// An encrypted item of a reply as the wire keeps it, stamped with the endpoint, model and account that made it
func stampedItem(kind, blob, issuer, model, account string) map[string]any {
	item := map[string]any{"type": kind, "encrypted_content": blob, "_issuer_kind": issuer, "_issuer_model": model}
	if account != "" {
		item[issuerAccount] = account
	}
	return item
}

// The blobs of what the carrier keeps, in order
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

// A newer checkpoint sheds only the older checkpoints of its own endpoint, model and account: a checkpoint another account, model or
// endpoint made stays, since the newer one can't stand in for it on that route, beside the reasoning that was never a checkpoint
// (upstream _drop_shadowed_checkpoint_rows, keyed on the issuer)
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
		{"its own route's older checkpoint", []map[string]any{stampedItem("compaction", "old", "acme-codex", "acme/fast-1", "acme/work"),
			stampedItem("reasoning", "thought", "acme-codex", "acme/fast-1", "acme/work")}, true, []string{"thought"}},
		{"another account's checkpoint", []map[string]any{stampedItem("compaction", "home", "acme-codex", "acme/fast-1", "acme/home")},
			false, []string{"home"}},
		{"another model's checkpoint", []map[string]any{stampedItem("compaction", "slow", "acme-codex", "acme/slow-2", "acme/work")},
			false, []string{"slow"}},
		{"another endpoint's checkpoint", []map[string]any{stampedItem("compaction", "elsewhere", "acme-relay", "acme/fast-1", "acme/work")},
			false, []string{"elsewhere"}},
		{"its own and another account's", []map[string]any{stampedItem("compaction", "old", "acme-codex", "acme/fast-1", "acme/work"),
			stampedItem("compaction", "home", "acme-codex", "acme/fast-1", "acme/home")}, true, []string{"home"}},
		{"its own route's checkpoint alone", []map[string]any{stampedItem("compaction", "old", "acme-codex", "acme/fast-1", "acme/work")},
			true, nil},
	} {
		raw := keptText(t, carried{Reasoning: c.kept})
		shed, changed := r.Shed(carrier, newer, raw)
		if changed != c.changed {
			t.Errorf("%s: the shed changed the carrier %v, want %v", c.name, changed, c.changed)
		}
		if got := keptBlobs(t, shed); !slices.Equal(got, c.want) {
			t.Errorf("%s: the carrier keeps %v, want %v", c.name, got, c.want)
		}
	}
}

// A blob is replayed only to the account whose credential made it: reasoning and checkpoints stamped for another account of the provider
// stay out of the request, those of the request's own account and those that name no account go in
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
			t.Errorf("the replayed item %v carries its account stamp", each.item)
		}
	}
	if want := []string{"own", "own-checkpoint", "unnamed"}; !slices.Equal(got, want) {
		t.Errorf("the request replays %v, want %v", got, want)
	}
}
