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

// Wire of the advisers of these tests: a call to a model named deaf* is told on arrived and waits for release whatever its context does,
// then answers late and is told on returned; a call to hears* is told on arrived and ends with the stop; any other model answers at once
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

// A helper client of the rig's providers and accounts whose calls go out on the wire
func advClient(rig *ledgerRig, r *run, wire *advWire) *auxiliary.Client {
	wires := &transport.Registry{}
	wires.Register(wire)
	return &auxiliary.Client{Tasks: rig.a.auxiliary, Config: rig.a.settings(r), Providers: rig.a.providers, Transports: wires,
		Credentials: rig.a.credentials}
}

// Holds abandonGrace at the wait for the test, restored as it ends
func advGrace(t *testing.T, grace time.Duration) {
	t.Helper()
	held := abandonGrace
	abandonGrace = grace
	t.Cleanup(func() { abandonGrace = held })
}

// Waits for n calls to arrive at the wire, failing the test past the deadline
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

// Asks the advisers on a goroutine of its own and gives what askAdvisers returns once it does
func advAsk(ctx context.Context, rig *ledgerRig, r *run, aux *auxiliary.Client, advisers []string) <-chan []advice {
	mix := &mixing{m: mixture{name: "acme-mix", provider: "acme", model: "a1", advisers: advisers, enabled: true},
		route: provider.Route{Provider: "acme", Model: "a1"}}
	history := []*sessionsv1.Message{{Role: sessionsv1.Role_ROLE_USER, Text: "Fix the failing build."}}
	settings := rig.a.settings(r)
	done := make(chan []advice, 1)
	go func() { done <- rig.a.askAdvisers(ctx, r, settings, aux, mix, history) }()
	return done
}

// What the run's waiting line says
func advWaiting(r *run) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.wait
}

// A stop ends the round of advice once the grace has passed though an adviser's call is still blocked: the turn goes on, every adviser
// that did not answer, the one that saw the stop and the one left behind, reports that the reply was stopped first, and the one left
// behind answers late into nothing and sets no waiting line (the owner's item 1, the same hang in the adviser fan-out)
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
		t.Fatal("the round of advice never ended after the stop while an adviser's call was blocked")
	}
	select {
	case model := <-wire.returned:
		t.Fatalf("the call to %s returned before it was released", model)
	default:
	}
	if len(out) != 2 {
		t.Fatalf("the round gave %d advices, want 2", len(out))
	}
	for i, each := range out {
		if !each.failed || each.text != "the reply was stopped first" {
			t.Errorf("adviser %d reports %+v, want that the reply was stopped first", i, each)
		}
	}
	kept := fmt.Sprintf("%+v", out)
	released()
	select {
	case <-wire.returned:
	case <-time.After(within):
		t.Fatal("the adviser left behind never returned after its release")
	}
	if got := fmt.Sprintf("%+v", out); got != kept {
		t.Errorf("the late answer changed the advice to %s", got)
	}
	if line := advWaiting(r); line != "" {
		t.Errorf("the late answer set the waiting line %q", line)
	}
}

// An adviser waiting for one of the eight slots when the stop comes never gets one: the round ends once the grace has passed, the provider
// has seen only the eight calls that held the slots, and every adviser reports that the reply was stopped first
func TestAnAdviserWaitingForASlotEndsAtTheStop(t *testing.T) {
	advGrace(t, 20*time.Millisecond)
	rig := ledgered(t, false)
	r := rig.run(t)
	wire := newAdvWire()
	// The calls left behind are released and seen back before the rig closes
	t.Cleanup(func() {
		close(wire.release)
		for range adviceWorkers {
			select {
			case <-wire.returned:
			case <-time.After(within):
				t.Error("an adviser call left behind never returned after its release")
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
		t.Fatal("the round of advice never ended after the stop while every slot was held")
	}
	if extra := len(wire.arrived); extra != 0 {
		t.Errorf("%d more adviser calls reached the provider after the slots were full", extra)
	}
	if len(out) != len(advisers) {
		t.Fatalf("the round gave %d advices, want %d", len(out), len(advisers))
	}
	for i, each := range out {
		if !each.failed || each.text != "the reply was stopped first" {
			t.Errorf("adviser %d reports %+v, want that the reply was stopped first", i, each)
		}
	}
}

// An adviser that answers keeps its advice, the round ending once it did with no stop and no grace to wait out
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
		t.Fatal("a round of one quick adviser never ended")
	}
	if len(out) != 1 || out[0].failed || out[0].text != "Check the import path." {
		t.Fatalf("the quick adviser reports %+v", out)
	}
}
