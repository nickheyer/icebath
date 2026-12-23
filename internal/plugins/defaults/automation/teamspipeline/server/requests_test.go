package server

import (
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/msgraph"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/teamspipeline/pipeline"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	teamspipelinev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/teamspipeline/v1"
)

// sentOnce verifies that a request sent twice with the same request ID takes effect once and gets the first answer the second time, and
// that the same request with another request ID, and with none, takes effect again. effects counts what the requests did.
func sentOnce[T proto.Message](t *testing.T, what string, send func(id string) (T, error), effects func() int) {
	t.Helper()
	before := effects()
	first, err := send("request-a")
	if err != nil {
		t.Fatalf("%s: the first request = %v", what, err)
	}
	if effects() == before {
		t.Fatalf("%s: the first request took no effect", what)
	}
	held := effects()
	again, err := send("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("%s: the request sent again with its request ID = %v, %v, want the first answer %v", what, again, err, first)
	}
	if effects() != held {
		t.Fatalf("%s: the request sent again with its request ID took effect again", what)
	}
	for _, id := range []string{"request-b", ""} {
		held := effects()
		if _, err := send(id); err != nil {
			t.Fatalf("%s: the request with request ID %q = %v, want it run again", what, id, err)
		}
		if effects() == held {
			t.Fatalf("%s: the request with request ID %q took no effect, want it run again", what, id)
		}
	}
}

// TestRunAndCommandSentAgainTakeEffectOnce verifies that Run sent again with the request ID of an earlier request answers as that
// request did without running the meeting job again, and that Command does not queue a second meeting, while another request ID, or
// none, runs and queues again.
func TestRunAndCommandSentAgainTakeEffectOnce(t *testing.T) {
	cfg, rpc := served(t)
	kept(t, cfg, &pipeline.Job{ID: "failed", Status: pipeline.Failed, Updated: time.Now().UTC(), Meeting: pipeline.Meeting{ID: "m1"}})
	// The profile has no Microsoft sign-in, so each run of the job fails at once and counts one more try.
	tries := func() int {
		job, _ := pipeline.Find(cfg, "failed")
		return job.Tries
	}
	sentOnce(t, "Run", func(id string) (*teamspipelinev1.JobResponse, error) {
		return rpc.Run(t.Context(), &teamspipelinev1.RunRequest{Id: "failed", RequestId: id})
	}, tries)
	jobs := func() int {
		listed, _ := pipeline.Jobs(cfg, nil, 0)
		return len(listed)
	}
	sentOnce(t, "Command", func(id string) (*teamspipelinev1.SaidResponse, error) {
		return rpc.Command(t.Context(), &teamspipelinev1.CommandRequest{Line: "ask m2", RequestId: id})
	}, jobs)
}

// TestMaintainSentAgainAnswersAsTheFirst verifies that Maintain sent again with the request ID of an earlier request gets that request's
// answer without maintaining the subscriptions again, also while another process holds the maintenance lock, and that another request
// ID, or none, maintains them again and meets the lock.
func TestMaintainSentAgainAnswersAsTheFirst(t *testing.T) {
	cfg, rpc := served(t)
	maintain := func(id string) (*teamspipelinev1.SaidResponse, error) {
		return rpc.Maintain(t.Context(), &teamspipelinev1.MaintainRequest{RequestId: id})
	}
	first, err := maintain("request-a")
	if err != nil {
		t.Fatalf("the first maintenance = %v", err)
	}
	release, free, err := fsx.TryLock(filepath.Join(msgraph.Folder(cfg), "keep.lock"))
	if err != nil || !free {
		t.Fatalf("taking the maintenance lock = %v, %v", free, err)
	}
	defer release()
	again, err := maintain("request-a")
	if err != nil || !proto.Equal(first, again) {
		t.Errorf("the maintenance sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if answer, err := maintain(id); err == nil {
			t.Errorf("the maintenance with request ID %q = %v, want it run again and stopped by the held lock", id, answer)
		}
	}
}
