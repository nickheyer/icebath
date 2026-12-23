package server

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	batchv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
)

// finished waits until the batch name of s runs in this process no more.
func (s *resumable) finished(name string) {
	if r := s.batches.going(s.cfg.Profile(), name); r != nil {
		<-r.over
	}
}

// TestAStartSentAgainStartsOneBatch verifies that a start sent again with the request ID of an earlier one gets the batch that one
// started without starting another, while another request ID and no request ID each start a batch of their own.
func TestAStartSentAgainStartsOneBatch(t *testing.T) {
	s := newResumable(t)
	demo, err := readRecord(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	rpc := service{config: s.root, batches: s.batches}
	start := func(request string) string {
		t.Helper()
		started, err := rpc.Start(t.Context(), &batchv1.StartRequest{Profile: "default", Options: &batchv1.Options{Dataset: demo.Dataset},
			RequestId: request})
		if err != nil {
			t.Fatalf("Start with request ID %q: %v", request, err)
		}
		name := started.GetBatch().GetOptions().GetName()
		s.finished(name)
		return name
	}
	first := start("go-1")
	if again := start("go-1"); again != first {
		t.Fatalf("a start sent again answered batch %q, want %q", again, first)
	}
	if got := len(s.batches.Records(s.cfg)); got != 2 {
		t.Fatalf("the profile holds %d batches after two starts with one request ID, want demo and %s", got, first)
	}
	other, bare := start("go-2"), start("")
	if other == first || bare == first || bare == other || len(s.batches.Records(s.cfg)) != 4 {
		t.Fatalf("another request ID started %q and none started %q beside %q, want three batches beside demo", other, bare, first)
	}
}

// TestAContinueSentAgainResumesTheBatchOnce verifies that a continue sent again with the request ID of an earlier one gets that one's
// answer without running the batch again, while another request ID and no request ID each run it again.
func TestAContinueSentAgainResumesTheBatchOnce(t *testing.T) {
	s := newResumable(t)
	rpc := service{config: s.root, batches: s.batches}
	resume := func(request string) *batchv1.BatchResponse {
		t.Helper()
		resumed, err := rpc.Continue(t.Context(), &batchv1.ChangeRequest{Profile: "default", Name: "demo", RequestId: request})
		if err != nil {
			t.Fatalf("Continue with request ID %q: %v", request, err)
		}
		s.finished("demo")
		return resumed
	}
	started := func() int64 {
		t.Helper()
		record, err := s.batches.Record(s.cfg, "demo")
		if err != nil {
			t.Fatal(err)
		}
		return record.Started.UnixNano()
	}
	first := resume("on-1")
	ran := started()
	if again := resume("on-1"); !proto.Equal(again, first) || started() != ran {
		t.Fatalf("a continue sent again answered %v and ran the batch from %d, want %v and the run from %d", again, started(), first, ran)
	}
	for _, request := range []string{"on-2", ""} {
		before := started()
		resume(request)
		if started() == before {
			t.Fatalf("a continue with request ID %q did not run the batch again", request)
		}
	}
}

// TestAStopAndARemoveSentAgainGetTheFirstAnswer verifies that a stop and a remove sent again with the request ID of an earlier one get
// that one's answer, the remove though the batch is gone, while a remove of the gone batch with another request ID or none is refused
// as not found.
func TestAStopAndARemoveSentAgainGetTheFirstAnswer(t *testing.T) {
	s := newResumable(t)
	rpc := service{config: s.root, batches: s.batches}
	type call func(context.Context, *batchv1.ChangeRequest) (*batchv1.ChangeResponse, error)
	change := func(made call, request string) (string, error) {
		changed, err := made(t.Context(), &batchv1.ChangeRequest{Profile: "default", Name: "demo", RequestId: request})
		return changed.GetMessage(), err
	}
	stop, remove := call(rpc.Stop), call(rpc.Remove)
	halted, err := change(stop, "halt-1")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := change(stop, "halt-1"); err != nil || again != halted {
		t.Fatalf("a stop sent again answered %q, %v, want %q", again, err, halted)
	}
	removed, err := change(remove, "drop-1")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := change(remove, "drop-1"); err != nil || again != removed {
		t.Fatalf("a remove sent again answered %q, %v, want %q", again, err, removed)
	}
	for _, request := range []string{"drop-2", ""} {
		if _, err := change(remove, request); connect.CodeOf(err) != connect.CodeNotFound {
			t.Errorf("a remove of the gone batch with request ID %q = %v, want NotFound", request, err)
		}
	}
}
