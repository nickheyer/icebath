package server

import (
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/gateway"
	gatewayv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/gateway/v1"
)

// pausing is a gateway host whose chat controls pause and resume the reconnection of a failed app, answering a pause of a paused app
// and a resume of a running one as the gateway does, with other words than the change itself.
type pausing struct {
	*fake
	held  bool
	calls int
}

func (p *pausing) MuteHolder(profile, _ string, _ gateway.Chat) (string, error) { return profile, nil }

func (p *pausing) Muted(string, string, gateway.Chat) gateway.Mute { return gateway.Mute{} }

func (p *pausing) SetMute(string, string, gateway.Chat, time.Time, time.Duration) (gateway.Mute, error) {
	return gateway.Mute{}, nil
}

func (p *pausing) Unmute(string, string, gateway.Chat, time.Time) (bool, error) { return false, nil }

func (p *pausing) Paused(string, string) (bool, string) { return p.held, "" }

func (p *pausing) PauseApp(_, name, _ string, pause bool) (string, error) {
	p.calls++
	if pause == p.held {
		return name + " is already in that state.", nil
	}
	p.held = pause
	if pause {
		return "Paused " + name + ".", nil
	}
	return "Resumed " + name + ".", nil
}

// TestReconnectActsOncePerRequestID verifies that Reconnect sent again with the request ID of an earlier one gets its answer and drops
// the connection no second time, and that another request ID, and none, reconnect again.
func TestReconnectActsOncePerRequestID(t *testing.T) {
	cfg := settings(t, "drum")
	host := &fake{statuses: []gateway.Status{{Platform: app("drum"), Wanted: true, State: gateway.Failed}}}
	s := serving(cfg, host, &installer{})
	reconnect := func(id string) *gatewayv1.ReconnectResponse {
		t.Helper()
		done, err := s.Reconnect(t.Context(), &gatewayv1.ReconnectRequest{App: "drum", RequestId: id})
		if err != nil {
			t.Fatalf("Reconnect with request ID %q: %v", id, err)
		}
		return done
	}
	first := reconnect("reconnect-a")
	if again := reconnect("reconnect-a"); !proto.Equal(again, first) || len(host.reconnects()) != 1 {
		t.Fatalf("Reconnect sent again with reconnect-a = %v after %v, want the first answer and one reconnect", again, host.reconnects())
	}
	reconnect("reconnect-b")
	reconnect("")
	if got := host.reconnects(); len(got) != 3 {
		t.Fatalf("reconnects after another request ID and none = %v, want three", got)
	}
}

// TestPauseActsOncePerRequestID verifies that Pause sent again with the request ID of an earlier one gets the first answer, not the one
// for an app paused already, and pauses no second time, and that another request ID, and none, ask the gateway again.
func TestPauseActsOncePerRequestID(t *testing.T) {
	cfg := settings(t, "drum")
	host := &pausing{fake: &fake{statuses: []gateway.Status{{Platform: app("drum"), Wanted: true, State: gateway.Failed}}}}
	s := &service{config: cfg, gateway: host, verbs: &Verbs{config: cfg, gateway: host}}
	pause := func(id string) *gatewayv1.PauseResponse {
		t.Helper()
		done, err := s.Pause(t.Context(), &gatewayv1.PauseRequest{App: "drum", Paused: true, RequestId: id})
		if err != nil {
			t.Fatalf("Pause with request ID %q: %v", id, err)
		}
		return done
	}
	first := pause("pause-a")
	if again := pause("pause-a"); !proto.Equal(again, first) || host.calls != 1 {
		t.Fatalf("Pause sent again with pause-a = %v after %d pauses, want the first answer %v and one pause", again, host.calls, first)
	}
	for _, id := range []string{"pause-b", ""} {
		if other := pause(id); proto.Equal(other, first) {
			t.Errorf("Pause with request ID %q = %v, want it run again and find the app paused", id, other)
		}
	}
	if host.calls != 3 {
		t.Errorf("pauses after another request ID and none = %d, want three", host.calls)
	}
}
