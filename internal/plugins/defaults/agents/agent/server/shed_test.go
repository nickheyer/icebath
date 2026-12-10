package server

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The carrier key of the shedding wire of the test
const shedKey = "test-wire"

// shedding is a wire whose replies keep, under its carrier key, one item a line, of which a line that starts checkpoint: is a checkpoint of
// the provider's own compaction
type shedding struct{}

func (shedding) Factories() map[provider.APIMode]provider.Factory { return nil }

func (shedding) Checkpointed(key string, carrier []byte) bool {
	return key == shedKey && bytes.Contains(carrier, []byte("checkpoint:"))
}

func (shedding) Shed(key string, _, carrier []byte) ([]byte, bool) {
	if key != shedKey {
		return carrier, false
	}
	lines := strings.Split(string(carrier), "\n")
	kept := slices.DeleteFunc(slices.Clone(lines), func(line string) bool { return strings.HasPrefix(line, "checkpoint:") })
	switch {
	case len(kept) == len(lines):
		return carrier, false
	case len(kept) == 0:
		return nil, true
	}
	return []byte(strings.Join(kept, "\n")), true
}

// A reply stored with a checkpoint of the provider's own compaction sheds the checkpoints the older replies of the session keep, each of
// their other items kept, and leaves itself whole. A reply without a checkpoint and a message of the user shed nothing
func TestANewerCheckpointShedsTheOlderOnes(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	rig.a.transports.Register(shedding{})
	stored := func(m *sessionsv1.Message) {
		t.Helper()
		if err := rig.a.append(rig.store, r, m); err != nil {
			t.Fatal(err)
		}
	}
	reply := func(items ...string) *sessionsv1.Message {
		return &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "a step", Carriers: map[string][]byte{shedKey: []byte(strings.Join(items, "\n"))}}
	}
	carried := func() []string {
		t.Helper()
		messages, err := rig.store.Messages(t.Context(), rig.id, sessions.All)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, m := range messages {
			if m.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				out = append(out, string(m.GetCarriers()[shedKey]))
			}
		}
		return out
	}
	stored(reply("reasoning:one", "checkpoint:one"))
	stored(&sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: "go on", Carriers: map[string][]byte{shedKey: []byte("checkpoint:user")}})
	stored(reply("reasoning:two"))
	if got, want := carried(), []string{"reasoning:one\ncheckpoint:one", "reasoning:two"}; !slices.Equal(got, want) {
		t.Fatalf("before a newer checkpoint the replies keep %q, want %q", got, want)
	}
	stored(reply("reasoning:three", "checkpoint:three"))
	if got, want := carried(), []string{"reasoning:one", "reasoning:two", "reasoning:three\ncheckpoint:three"}; !slices.Equal(got, want) {
		t.Fatalf("after a newer checkpoint the replies keep %q, want %q", got, want)
	}
}
