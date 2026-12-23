package transport

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/transport"
)

// keptText marshals a carried struct into JSON bytes for testing.
func keptText(t *testing.T, kept carried) []byte {
	t.Helper()
	data, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Verify that Checkpointed, Shed, and Registry.Shedder drop compaction checkpoints while preserving other reasoning items, messages, and phase.
func TestShedDropsTheCheckpointsOfAReply(t *testing.T) {
	r := &registrant{}
	checkpointItem := map[string]any{"type": "compaction", "encrypted_content": "c1"}
	reasoningItem := map[string]any{"type": "reasoning", "encrypted_content": "r1"}
	messageItem := map[string]any{"type": "message", "id": "m1"}
	both := keptText(t, carried{Reasoning: []map[string]any{checkpointItem, reasoningItem, checkpointItem}, Messages: []map[string]any{messageItem},
		Phase: "final_answer"})
	plain := keptText(t, carried{Reasoning: []map[string]any{reasoningItem}})
	alone := keptText(t, carried{Reasoning: []map[string]any{checkpointItem, checkpointItem}})
	unreadable := []byte("not a carrier")

	for label, c := range map[string]struct {
		key  string
		raw  []byte
		want bool
	}{
		"a checkpoint and more":   {carrier, both, true},
		"checkpoints alone":       {carrier, alone, true},
		"no checkpoint":           {carrier, plain, false},
		"another key":             {"other", both, false},
		"an unreadable carrier":   {carrier, unreadable, false},
		"nil carrier":             {carrier, nil, false},
		"empty key and nil bytes": {"", nil, false},
	} {
		if got := r.Checkpointed(c.key, c.raw); got != c.want {
			t.Errorf("%s: Checkpointed = %v, want %v", label, got, c.want)
		}
	}

	shed, changed := r.Shed(carrier, alone, both)
	if !changed {
		t.Fatalf("Shed did not modify carrier with checkpoints")
	}
	var kept carried
	if err := json.Unmarshal(shed, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept.Reasoning) != 1 || kept.Reasoning[0]["type"] != "reasoning" || kept.Reasoning[0]["encrypted_content"] != "r1" ||
		len(kept.Messages) != 1 || kept.Messages[0]["id"] != "m1" || kept.Phase != "final_answer" {
		t.Errorf("unexpected shed carrier: %+v", kept)
	}
	if shed, changed := r.Shed(carrier, alone, alone); !changed || shed != nil {
		t.Errorf("Shed(checkpoints only) = (%s, %v), want (nil, true)", shed, changed)
	}
	for label, c := range map[string]struct {
		key string
		raw []byte
	}{
		"no checkpoint":         {carrier, plain},
		"another key":           {"other", both},
		"an unreadable carrier": {carrier, unreadable},
	} {
		if shed, changed := r.Shed(c.key, alone, c.raw); changed || !bytes.Equal(shed, c.raw) {
			t.Errorf("%s: Shed = (%s, %v), want unchanged (%s, false)", label, shed, changed, c.raw)
		}
	}

	root, nested := &transport.Registry{}, &transport.Registry{}
	nested.Register(r)
	root.Register(nested)
	if found := root.Shedder(carrier, both); found != transport.Shedder(r) {
		t.Errorf("Shedder(checkpoint) = %v, want %v", found, r)
	}
	if found := root.Shedder(carrier, plain); found != nil {
		t.Errorf("Shedder(no checkpoint) = %v, want nil", found)
	}
	if found := root.Shedder("other", both); found != nil {
		t.Errorf("Shedder(other key) = %v, want nil", found)
	}
	var none *transport.Registry
	if found := none.Shedder(carrier, both); found != nil {
		t.Errorf("nil Registry.Shedder = %v, want nil", found)
	}
}
