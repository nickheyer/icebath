package server

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/doctor"
	doctorconfig "github.com/lotekrelay/icebath/v2/internal/doctor/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	doctorv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/doctor/v1/doctorv1connect"
)

// TestDismissAnswersARepeatOnce verifies that restoring a dismissed finding sent again with the same request ID gets the first answer and
// does not restore it again once it was dismissed anew, and that another request ID, and none, restore it again.
func TestDismissAnswersARepeatOnce(t *testing.T) {
	repaired := map[string]*atomic.Int32{"one": {}, "two": {}}
	cfg, dr := doctorIn(t, pair(repaired))
	services := connect.NewServer()
	doctorv1connect.RegisterDoctorServiceHandler(services, &service{config: cfg, doctor: dr})
	c := doctorv1connect.NewDoctorServiceClient(connect.NewClient(connectinprocess.New(services)))
	const ref = "sys.pair/one"
	dismiss := func() {
		if err := dr.Dismiss(cfg, ref, false, doctor.Ask{}); err != nil {
			t.Fatal(err)
		}
	}
	restored := func() bool { return !slices.Contains(cfg.GetStringSlice(doctorconfig.Dismissed), ref) }
	restore := func(id string) (*doctorv1.DismissResponse, error) {
		return c.Dismiss(t.Context(), &doctorv1.DismissRequest{Ref: ref, Restore: true, RequestId: id})
	}
	dismiss()
	first, err := restore("request-a")
	if err != nil || !restored() {
		t.Fatalf("restoring a dismissed finding = %v, %v, want it restored", first, err)
	}
	dismiss()
	if again, err := restore("request-a"); err != nil || !proto.Equal(first, again) || restored() {
		t.Errorf("the restore sent again with its request ID = %v, %v (restored %t), want the first answer and the finding left dismissed",
			again, err, restored())
	}
	for _, id := range []string{"request-b", ""} {
		if _, err := restore(id); err != nil || !restored() {
			t.Errorf("the restore with request ID %q = %v (restored %t), want the finding restored again", id, err, restored())
		}
		dismiss()
	}
}

// TestAnswerToAnAskAnswersARepeatOnce verifies that a client's answer to an ask sent again with the same request ID gets the first
// answer, which delivered it, while the same answer with another request ID, or none, is told the ask is gone.
func TestAnswerToAnAskAnswersARepeatOnce(t *testing.T) {
	cfg, dr := doctorIn(t)
	srv := server.New(cfg)
	t.Cleanup(func() { srv.Close() })
	verbs := Register(srv, cfg, dr)
	const window = "00000000000000a1"
	interceptor := connect.ClientInterceptor(func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				info.RequestHeader().Set(server.WindowHeader, window)
			}
			return next(ctx, spec)
		}
	})
	c := doctorv1connect.NewDoctorClientServiceClient(connect.NewClient(connectinprocess.New(srv.Services()), interceptor))
	asks, _, done := verbs.clients.asks.Open(window)
	defer done()
	delivered := make(chan *doctorv1.AnswerRequest, 1)
	go func() {
		answer, _ := verbs.clients.asks.Ask(t.Context(), window, func(id string) *doctorv1.Ask { return &doctorv1.Ask{Id: id} },
			func(id string) *doctorv1.Ask { return &doctorv1.Ask{Id: id, Ended: true} })
		delivered <- answer
	}()
	ask := <-asks
	send := func(id string) (*doctorv1.AnswerResponse, error) {
		return c.Answer(t.Context(), &doctorv1.AnswerRequest{Id: ask.GetId(), Error: "The client could not run its checks.", RequestId: id})
	}
	first, err := send("request-a")
	if err != nil || first.GetGone() {
		t.Fatalf("the answer to a waiting ask = %v, %v, want it delivered", first, err)
	}
	if got := <-delivered; got.GetError() != "The client could not run its checks." {
		t.Errorf("the ask got %v, want the client's answer", got)
	}
	if again, err := send("request-a"); err != nil || !proto.Equal(first, again) {
		t.Errorf("the answer sent again with its request ID = %v, %v, want the first answer %v", again, err, first)
	}
	for _, id := range []string{"request-b", ""} {
		if other, err := send(id); err != nil || !other.GetGone() {
			t.Errorf("the answer with request ID %q = %v, %v, want it told the ask is gone", id, other, err)
		}
	}
}
