package server

import (
	"context"
	"slices"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/memory"
	memoryconfig "github.com/lotekrelay/icebath/v2/internal/memory/config"
	memoryv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/memory/v1"
)

// sentOnce verifies that send with the request ID request-a takes effect, that the same request sent again after undo put back what it
// changed gets the first answer and takes no effect, and that send with the request ID request-b and with none takes effect again. took
// reports whether the change is in place.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), took func() bool, undo func()) {
	t.Helper()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if !took() {
		t.Fatalf("%s: the first request took no effect", what)
	}
	undo()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if took() {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if !took() {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
		undo()
	}
}

// recall is an external memory service that needs nothing, which Setup can choose.
type recall struct{}

func (recall) Kinds() []memory.Kind { return []memory.Kind{{Name: "recall", Title: "Recall"}} }

// TestNoteChangesAnswerARepeatOnce verifies, for every MemoryService call that takes a request ID, that a request sent again with the
// same request ID gets the first answer and does nothing twice, also after what it changed was put back, and that the same request with
// another request ID, and with none, acts again: a staged write approved or dropped once is then found gone.
func TestNoteChangesAnswerARepeatOnce(t *testing.T) {
	s := journeying(t)
	ctx := context.Background()
	cfg := s.config.In("default")
	store := s.memory.StoreOf(cfg)
	holds := func(text string) bool {
		held, _ := store.Held(memory.Notes)
		return slices.Contains(held, text)
	}
	add := func(text string) func() {
		return func() {
			if result, err := store.Add(ctx, memory.Notes, text); err != nil || !result.OK() {
				t.Fatalf("adding %q = %+v, %v", text, result, err)
			}
		}
	}
	remove := func(text string) func() {
		return func() {
			if result, err := store.Remove(ctx, memory.Notes, text); err != nil || !result.OK() {
				t.Fatalf("removing %q = %+v, %v", text, result, err)
			}
		}
	}

	const added = "The build needs Go 1.27."
	sentOnce(t, "Add", func(id string) (*memoryv1.ChangeResponse, error) {
		return s.Add(ctx, &memoryv1.AddRequest{Profile: "default", Target: memory.Notes, Text: added, RequestId: id})
	}, func() bool { return holds(added) }, remove(added))

	const before, after = "The tests run with make test.", "The tests run with make test from the repository root."
	add(before)()
	sentOnce(t, "Edit", func(id string) (*memoryv1.ChangeResponse, error) {
		return s.Edit(ctx, &memoryv1.EditRequest{Profile: "default", Target: memory.Notes, Entry: before, Text: after, RequestId: id})
	}, func() bool { return holds(after) }, func() {
		if result, err := store.Set(ctx, memory.Notes, after, before); err != nil || !result.OK() {
			t.Fatalf("putting the entry back = %+v, %v", result, err)
		}
	})

	sentOnce(t, "Remove", func(id string) (*memoryv1.ChangeResponse, error) {
		return s.Remove(ctx, &memoryv1.RemoveRequest{Profile: "default", Target: memory.Notes, Entry: before, RequestId: id})
	}, func() bool { return !holds(before) }, add(before))

	node := func(text string) string {
		t.Helper()
		journey, err := s.Journey(ctx, &memoryv1.JourneyRequest{Profile: "default", Kind: memory.NodeMemory})
		if err != nil {
			t.Fatal(err)
		}
		for _, found := range journey.GetNodes() {
			if held, err := s.Node(ctx, &memoryv1.NodeRequest{Profile: "default", Id: found.GetId()}); err == nil && held.GetText() == text {
				return found.GetId()
			}
		}
		t.Fatalf("no journey node holds %q", text)
		return ""
	}
	id := node(before)
	sentOnce(t, "EditNode", func(key string) (*memoryv1.ChangeResponse, error) {
		return s.EditNode(ctx, &memoryv1.EditNodeRequest{Profile: "default", Id: id, Text: after, RequestId: key})
	}, func() bool { return holds(after) }, func() {
		if result, err := store.Set(ctx, memory.Notes, after, before); err != nil || !result.OK() {
			t.Fatalf("putting the entry back = %+v, %v", result, err)
		}
	})
	sentOnce(t, "DeleteNode", func(key string) (*memoryv1.ChangeResponse, error) {
		return s.DeleteNode(ctx, &memoryv1.DeleteNodeRequest{Profile: "default", Id: id, RequestId: key})
	}, func() bool { return !holds(before) }, add(before))

	sentOnce(t, "Reset", func(key string) (*memoryv1.ResetResponse, error) {
		return s.Reset(ctx, &memoryv1.ResetRequest{Profile: "default", Target: memory.Notes, RequestId: key})
	}, func() bool { return !holds(before) }, add(before))

	s.memory.Register(recall{})
	sentOnce(t, "Setup", func(key string) (*memoryv1.SetupResponse, error) {
		return s.Setup(ctx, &memoryv1.SetupRequest{Profile: "default", Service: "recall", RequestId: key})
	}, func() bool { return cfg.GetString(memoryconfig.Service) == "recall" }, func() {
		if err := cfg.Change(memoryconfig.Service, ""); err != nil {
			t.Fatal(err)
		}
	})

	for _, decide := range []struct {
		what string
		send func(request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error)
		took func() bool
	}{
		{"Approve", func(request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error) {
			return s.Approve(ctx, request)
		},
			func() bool { return holds("A staged note.") }},
		{"Reject", func(request *memoryv1.PendingRequest) (*memoryv1.ChangeResponse, error) {
			return s.Reject(ctx, request)
		},
			func() bool { return !holds("A staged note.") }},
	} {
		staged, err := store.Pending().Stage(ctx, memory.Staged{Target: memory.Notes, Origin: memory.OriginAgent,
			Ops: []memory.Op{{Action: memory.OpAdd, Content: "A staged note."}}}, "a test")
		if err != nil {
			t.Fatal(err)
		}
		request := func(key string) *memoryv1.PendingRequest {
			return &memoryv1.PendingRequest{Profile: "default", Id: staged.ID, RequestId: key}
		}
		first, err := decide.send(request("request-a"))
		if err != nil || !decide.took() {
			t.Fatalf("%s of a staged write = %v, %v, want it decided", decide.what, first, err)
		}
		if again, err := decide.send(request("request-a")); err != nil || !proto.Equal(first, again) {
			t.Errorf("%s sent again with its request ID = %v, %v, want the first answer %v", decide.what, again, err, first)
		}
		for _, key := range []string{"request-b", ""} {
			if _, err := decide.send(request(key)); connect.CodeOf(err) != connect.CodeNotFound {
				t.Errorf("%s with request ID %q = %v, want it run again and the write found gone", decide.what, key, err)
			}
		}
		if holds("A staged note.") {
			remove("A staged note.")()
		}
	}
}
