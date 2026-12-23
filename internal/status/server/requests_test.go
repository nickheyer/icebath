package server

import (
	"context"
	"testing"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connectinprocess"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/server"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

// TestStatusAnswerToAnAskAnswersARepeatOnce verifies that a client's answer to a status ask sent again with the same request ID gets the
// first answer, which delivered it, while the same answer with another request ID, or none, is told the ask is gone.
func TestStatusAnswerToAnAskAnswersARepeatOnce(t *testing.T) {
	srv, _, _, asked := setupStatusServer(t, nil)
	const window = "00000000000000a1"
	interceptor := connect.ClientInterceptor(func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			if info, ok := connect.CallInfoForClientContext(ctx); ok {
				info.RequestHeader().Set(server.WindowHeader, window)
			}
			return next(ctx, spec)
		}
	})
	c := statusv1connect.NewStatusClientServiceClient(connect.NewClient(connectinprocess.New(srv.Services()), interceptor))
	asks, _, done := asked.asks.Open(window)
	defer done()
	delivered := make(chan *statusv1.AnswerRequest, 1)
	go func() {
		answer, _ := asked.asks.Ask(t.Context(), window, func(id string) *statusv1.Ask { return &statusv1.Ask{Id: id} },
			func(id string) *statusv1.Ask { return &statusv1.Ask{Id: id, Ended: true} })
		delivered <- answer
	}()
	ask := <-asks
	send := func(id string) (*statusv1.AnswerResponse, error) {
		return c.Answer(t.Context(), &statusv1.AnswerRequest{Id: ask.GetId(), Late: 1, RequestId: id})
	}
	first, err := send("request-a")
	if err != nil || first.GetGone() {
		t.Fatalf("the answer to a waiting ask = %v, %v, want it delivered", first, err)
	}
	if got := <-delivered; got.GetLate() != 1 {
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
