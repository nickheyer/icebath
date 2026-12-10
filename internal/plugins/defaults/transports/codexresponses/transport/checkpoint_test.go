package transport

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/transport"
)

// keptText returns the carrier text a reply keeps for what it carried
func keptText(t *testing.T, kept carried) []byte {
	t.Helper()
	data, err := json.Marshal(kept)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A reply's carrier holds a checkpoint when one of its reasoning items is a compaction item, and only under this transport's key. A shed
// drops every compaction item and keeps the other reasoning items, the message items and the phase, leaves a carrier without a checkpoint,
// one of another key and one it can't read as they were, and leaves nothing of a carrier that held checkpoints alone. The registry finds
// the registrant through a nested registry for a carrier that holds a checkpoint, and none for any other carrier or for no registry
// (upstream _is_checkpoint_item and _drop_shadowed_checkpoint_rows)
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
		"a checkpoint and more":    {carrier, both, true},
		"checkpoints alone":        {carrier, alone, true},
		"no checkpoint":            {carrier, plain, false},
		"another key":              {"other", both, false},
		"an unreadable carrier":    {carrier, unreadable, false},
		"no carrier":               {carrier, nil, false},
		"an empty key and nothing": {"", nil, false},
	} {
		if got := r.Checkpointed(c.key, c.raw); got != c.want {
			t.Errorf("%s: Checkpointed = %v, want %v", label, got, c.want)
		}
	}

	shed, changed := r.Shed(carrier, alone, both)
	if !changed {
		t.Fatalf("the shed of a carrier with checkpoints changed nothing")
	}
	var kept carried
	if err := json.Unmarshal(shed, &kept); err != nil {
		t.Fatal(err)
	}
	if len(kept.Reasoning) != 1 || kept.Reasoning[0]["type"] != "reasoning" || kept.Reasoning[0]["encrypted_content"] != "r1" ||
		len(kept.Messages) != 1 || kept.Messages[0]["id"] != "m1" || kept.Phase != "final_answer" {
		t.Errorf("the shed carrier keeps %+v", kept)
	}
	if shed, changed := r.Shed(carrier, alone, alone); !changed || shed != nil {
		t.Errorf("the shed of checkpoints alone answered %s, %v, want nothing and a change", shed, changed)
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
			t.Errorf("%s: the shed answered %s, %v, want the carrier as it was", label, shed, changed)
		}
	}

	root, nested := &transport.Registry{}, &transport.Registry{}
	nested.Register(r)
	root.Register(nested)
	if found := root.Shedder(carrier, both); found != transport.Shedder(r) {
		t.Errorf("the registry found %v for a carrier with a checkpoint, want the registrant", found)
	}
	if found := root.Shedder(carrier, plain); found != nil {
		t.Errorf("the registry found %v for a carrier without a checkpoint", found)
	}
	if found := root.Shedder("other", both); found != nil {
		t.Errorf("the registry found %v for a carrier of another key", found)
	}
	var none *transport.Registry
	if found := none.Shedder(carrier, both); found != nil {
		t.Errorf("no registry found %v", found)
	}
}
