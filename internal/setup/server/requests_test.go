package server

import (
	"context"
	"sync/atomic"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/setup"
	"github.com/lotekrelay/icebath/v2/pkg/firstrun"
	setupv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/setup/v1"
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

// TestSetupRequestsSentAgainTakeEffectOnce verifies that Mark, Prove, Reset, ApplyBlank, Start and Skip sent again with the request ID of
// an earlier request answer as that request did and change the run once, and run again under another request ID or none.
func TestSetupRequestsSentAgainTakeEffectOnce(t *testing.T) {
	svc, _, _, st := testSetupService(t)
	var proofs atomic.Int32
	st.Register(testRegistrant{
		steps: []setup.Step{{
			Step: firstrun.Step{ID: "model", Title: "Model", Order: 20, Needed: true, Proves: true},
			Look: func(context.Context, *config.Config, setup.Caller) firstrun.Found {
				return firstrun.Found{Said: "No model set."}
			},
			Prove: func(context.Context, *config.Config, setup.Caller) (setup.Proof, error) {
				proofs.Add(1)
				return setup.Proof{Worked: true, Said: "Model replied."}, nil
			},
		}},
		blanks: []setup.Blank{{Key: "test.feature", To: false, Title: "Test feature", Said: "off"}},
	})
	var changes, skips atomic.Int32
	defer st.Listen(func(change setup.Change) {
		changes.Add(1)
		if change.Ended == setup.EndSkipped {
			skips.Add(1)
		}
	})()
	changed := func() int { return int(changes.Load()) }
	ctx := context.Background()

	sentOnce(t, "Mark", func(id string) (*setupv1.PlanResponse, error) {
		return svc.Mark(ctx, &setupv1.MarkRequest{Action: setupv1.MarkAction_MARK_ACTION_VIEW, About: "model", RequestId: id})
	}, changed)
	sentOnce(t, "Prove", func(id string) (*setupv1.ProveResponse, error) {
		return svc.Prove(ctx, &setupv1.ProveRequest{Step: "model", RequestId: id})
	}, func() int { return int(proofs.Load()) })
	sentOnce(t, "Reset", func(id string) (*setupv1.PlanResponse, error) {
		return svc.Reset(ctx, &setupv1.ResetRequest{RequestId: id})
	}, changed)
	sentOnce(t, "ApplyBlank", func(id string) (*setupv1.BlankResponse, error) {
		return svc.ApplyBlank(ctx, &setupv1.ApplyBlankRequest{RequestId: id})
	}, changed)
	sentOnce(t, "Start", func(id string) (*setupv1.PlanResponse, error) {
		return svc.Start(ctx, &setupv1.StartRequest{Rerun: true, RequestId: id})
	}, changed)
	// Each Skip ends a run opened again just before it, so every Skip that runs has a run to end.
	sentOnce(t, "Skip", func(id string) (*setupv1.SkipResponse, error) {
		if _, err := svc.Start(ctx, &setupv1.StartRequest{Rerun: true}); err != nil {
			return nil, err
		}
		return svc.Skip(ctx, &setupv1.SkipRequest{RequestId: id})
	}, func() int { return int(skips.Load()) })
}
