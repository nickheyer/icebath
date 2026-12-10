package server

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// advWire simulates adviser calls: deaf* blocks until released, hears* cancels on ctx.Done, and all others reply immediately.
type advWire struct {
	arrived  chan string
	returned chan string
	release  chan struct{}
}

func newAdvWire() *advWire {
	return &advWire{arrived: make(chan string, 64), returned: make(chan string, 64), release: make(chan struct{})}
}

func (w *advWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return &advCall{wire: w, route: route}, nil
	}}
}

type advCall struct {
	wire  *advWire
	route provider.Route
}

func (c *advCall) Route() provider.Route { return c.route }

func (c *advCall) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	model := c.route.Model
	answer := func(text string) *provider.Response {
		return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: text}}
	}
	switch {
	case len(model) >= 4 && model[:4] == "deaf":
		c.wire.arrived <- model
		<-c.wire.release
		defer func() { c.wire.returned <- model }()
		return answer("Late advice from " + model + "."), nil
	case len(model) >= 5 && model[:5] == "hears":
		c.wire.arrived <- model
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return answer("Check the import path."), nil
}

// advClient creates an auxiliary client wired to the test transport.
func advClient(rig *ledgerRig, r *run, wire *advWire) *auxiliary.Client {
	wires := &transport.Registry{}
	wires.Register(wire)
	return &auxiliary.Client{Tasks: rig.a.auxiliary, Config: rig.a.settings(r), Providers: rig.a.providers, Transports: wires,
		Credentials: rig.a.credentials}
}

// advGrace overrides abandonGrace for the duration of the test.
func advGrace(t *testing.T, grace time.Duration) {
	t.Helper()
	held := abandonGrace
	abandonGrace = grace
	t.Cleanup(func() { abandonGrace = held })
}

// advArrivals waits for n adviser calls to reach the transport.
func advArrivals(t *testing.T, wire *advWire, n int) []string {
	t.Helper()
	var got []string
	deadline := time.After(within)
	for len(got) < n {
		select {
		case model := <-wire.arrived:
			got = append(got, model)
		case <-deadline:
			t.Fatalf("only %d of %d adviser calls reached the provider: %v", len(got), n, got)
		}
	}
	return got
}

// advAsk runs askAdvisers asynchronously and returns a channel for the results.
func advAsk(ctx context.Context, rig *ledgerRig, r *run, aux *auxiliary.Client, advisers []string) <-chan []advice {
	mix := &mixing{m: mixture{name: "acme-mix", provider: "acme", model: "a1", advisers: advisers, enabled: true},
		route: provider.Route{Provider: "acme", Model: "a1"}}
	history := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Fix the failing build."}}
	settings := rig.a.settings(r)
	done := make(chan []advice, 1)
	go func() { done <- rig.a.askAdvisers(ctx, r, settings, aux, mix, history) }()
	return done
}

// advWaiting returns the run's current wait status line.
func advWaiting(r *run) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wait
}

// TestAStopLeavesABlockedAdviserBehind verifies that cancelling ends the advice round after the grace period without waiting for blocked calls.
func TestAStopLeavesABlockedAdviserBehind(t *testing.T) {
	advGrace(t, 20*time.Millisecond)
	rig := ledgered(t, false)
	r := rig.run(t)
	wire := newAdvWire()
	released := sync.OnceFunc(func() { close(wire.release) })
	t.Cleanup(released)
	aux := advClient(rig, r, wire)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := advAsk(ctx, rig, r, aux, []string{"acme:deaf", "acme:hears"})
	advArrivals(t, wire, 2)
	stop()
	var out []advice
	select {
	case out = <-done:
	case <-time.After(within):
		t.Fatal("advice round did not end after cancellation while an adviser call was blocked")
	}
	select {
	case model := <-wire.returned:
		t.Fatalf("call to %s returned before release", model)
	default:
	}
	if len(out) != 2 {
		t.Fatalf("advice count = %d, want 2", len(out))
	}
	for i, each := range out {
		if !each.failed || each.text != "the reply was stopped first" {
			t.Errorf("adviser %d = %+v, want stopped failure", i, each)
		}
	}
	kept := fmt.Sprintf("%+v", out)
	released()
	select {
	case <-wire.returned:
	case <-time.After(within):
		t.Fatal("blocked adviser never returned after release")
	}
	if got := fmt.Sprintf("%+v", out); got != kept {
		t.Errorf("late response mutated advice to %s", got)
	}
	if line := advWaiting(r); line != "" {
		t.Errorf("late response set wait line %q, want empty", line)
	}
}

// TestAnAdviserWaitingForASlotEndsAtTheStop verifies that queued advisers do not start after cancellation.
func TestAnAdviserWaitingForASlotEndsAtTheStop(t *testing.T) {
	advGrace(t, 20*time.Millisecond)
	rig := ledgered(t, false)
	r := rig.run(t)
	wire := newAdvWire()
	// Release blocked calls before cleanup closes the rig.
	t.Cleanup(func() {
		close(wire.release)
		for range adviceWorkers {
			select {
			case <-wire.returned:
			case <-time.After(within):
				t.Error("blocked adviser call never returned after release")
				return
			}
		}
	})
	aux := advClient(rig, r, wire)
	var advisers []string
	for i := range adviceWorkers + 1 {
		advisers = append(advisers, fmt.Sprintf("acme:deaf%d", i))
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := advAsk(ctx, rig, r, aux, advisers)
	advArrivals(t, wire, adviceWorkers)
	stop()
	var out []advice
	select {
	case out = <-done:
	case <-time.After(within):
		t.Fatal("advice round did not end after cancellation with all slots full")
	}
	if extra := len(wire.arrived); extra != 0 {
		t.Errorf("%d extra adviser calls reached the provider after slots filled", extra)
	}
	if len(out) != len(advisers) {
		t.Fatalf("advice count = %d, want %d", len(out), len(advisers))
	}
	for i, each := range out {
		if !each.failed || each.text != "the reply was stopped first" {
			t.Errorf("adviser %d = %+v, want stopped failure", i, each)
		}
	}
}

// TestAnAdviserThatAnsweredKeepsItsAdvice verifies that a fast adviser completes immediately without waiting for the grace period.
func TestAnAdviserThatAnsweredKeepsItsAdvice(t *testing.T) {
	rig := ledgered(t, false)
	r := rig.run(t)
	wire := newAdvWire()
	aux := advClient(rig, r, wire)
	done := advAsk(context.Background(), rig, r, aux, []string{"acme:quick"})
	var out []advice
	select {
	case out = <-done:
	case <-time.After(within):
		t.Fatal("quick adviser round timed out")
	}
	if len(out) != 1 || out[0].failed || out[0].text != "Check the import path." {
		t.Fatalf("quick adviser output = %+v", out)
	}
}
