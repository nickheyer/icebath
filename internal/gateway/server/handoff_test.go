package server

import (
	"context"
	"strconv"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
)

// mover is a gateway host that also moves sessions to chat apps, recording each handoff it queues.
type mover struct {
	*fake
	mu     sync.Mutex
	queued []string
}

func (m *mover) Handoff(_ context.Context, cfg *config.Config, session, app string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queued = append(m.queued, cfg.Profile()+"/"+session+"/"+app)
	return "Moved to " + app + ", handoff " + strconv.Itoa(len(m.queued)) + ".", nil
}

func (m *mover) Handing(context.Context, *config.Config, string) (gateway.HandoffStatus, error) {
	return gateway.HandoffStatus{}, nil
}

func (m *mover) AbandonHandoff(context.Context, *config.Config, string, string) (bool, gateway.HandoffStatus, error) {
	return false, gateway.HandoffStatus{}, nil
}

// handoffs returns how many handoffs the mover queued.
func (m *mover) handoffs() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queued)
}

// TestHandoffMovesASessionOncePerRequestID verifies that Handoff sent again with the same request ID gets the first answer and queues
// the move once, while another request ID and a request with no request ID each queue it again.
func TestHandoffMovesASessionOncePerRequestID(t *testing.T) {
	cfg := settings(t, "pigeon")
	host := &mover{fake: &fake{statuses: []gateway.Status{{Platform: app("pigeon")}}}}
	s := &service{config: cfg, gateway: host, verbs: &Verbs{config: cfg, gateway: host}}
	ctx := t.Context()
	hand := func(id string) *gatewayv1.HandoffResponse {
		t.Helper()
		answer, err := s.Handoff(ctx, &gatewayv1.HandoffRequest{Session: "session-a", App: "pigeon", RequestId: id})
		if err != nil {
			t.Fatalf("handing session-a to pigeon with request ID %q: %v", id, err)
		}
		return answer
	}
	first, again := hand("handoff-a"), hand("handoff-a")
	if !proto.Equal(first, again) || host.handoffs() != 1 || first.GetAppTitle() != "The pigeon" {
		t.Fatalf("Handoff sent twice with handoff-a = %v then %v after %d moves, want the first answer twice and one move", first, again,
			host.handoffs())
	}
	if other := hand("handoff-b"); other.GetMessage() == first.GetMessage() || host.handoffs() != 2 {
		t.Errorf("Handoff with handoff-b = %v after %d moves, want a second move", other, host.handoffs())
	}
	if bare := hand(""); bare.GetMessage() == first.GetMessage() || host.handoffs() != 3 {
		t.Errorf("Handoff with no request ID = %v after %d moves, want a third move", bare, host.handoffs())
	}
}
