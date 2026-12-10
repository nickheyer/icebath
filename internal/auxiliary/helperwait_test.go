package auxiliary

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Every wait of these tests is bounded by this, so a call that never returns fails its test instead of hanging it
const helperWithin = 30 * time.Second

// Model listing of the provider acme that never answers until released: each read is told on asked
type stuckListing struct {
	asked   chan struct{}
	release chan struct{}
}

func (l *stuckListing) Kinds() []string { return []string{"acme"} }

func (l *stuckListing) List(_ context.Context, _ *models.Env) ([]provider.Facts, bool) {
	l.asked <- struct{}{}
	<-l.release
	return []provider.Facts{{ID: "acme/cheap-1", Tools: provider.Yes, Window: 200000}}, true
}

// A helper client of a profile with the provider acme connected, whose model listing is the stuck one
func stuckHelper(t *testing.T) (*Client, *stuckListing) {
	t.Helper()
	cfg := config.New(t.TempDir())
	providers := provider.New(cfg)
	providers.Register(testSpecs{specs: []provider.Spec{{Name: "acme", BaseURL: "https://acme.test/v1", Mode: provider.ModeChatCompletions,
		Auth: provider.AuthAPIKey}}})
	tasks, catalog := hosted(cfg, &providers.Registry)
	listing := &stuckListing{asked: make(chan struct{}, 8), release: make(chan struct{})}
	catalog.Register(listing)
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme"})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	settings := cfg.In("default")
	if _, err := providers.Add(settings, "acme", "", "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := providers.Connect(settings, "acme", "", "", "", map[string]any{providerconfig.APIKeyField: "key-default"}); err != nil {
		t.Fatal(err)
	}
	return &Client{Tasks: tasks, Config: settings, Providers: &providers.Registry, Credentials: &creds.Registry}, listing
}

// Starts Helper on a goroutine of its own and gives what it returns once it does, the channel closed after
func helperOf(ctx context.Context, c *Client) <-chan string {
	done := make(chan string, 1)
	go func() {
		done <- c.Helper(ctx, "acme")
		close(done)
	}()
	return done
}

// As the test ends, before its settings close and its folder goes: releases the listing, waits for the lookup still out, and asks once
// more, which waits for any read of the listing still under way, so nothing writes the folder after the test
func releasing(t *testing.T, c *Client, listing *stuckListing, out <-chan string) {
	t.Cleanup(func() {
		close(listing.release)
		select {
		case <-out:
		case <-time.After(helperWithin):
			t.Error("a helper lookup never returned after the listing was released")
			return
		}
		c.Helper(context.Background(), "acme")
	})
}

// A caller that asks the helper model while another caller's read of the provider's listing is under way ends when its own context ends,
// the listing still blocked
func TestHelperEndsAtItsContextWhileAnotherReadsTheListing(t *testing.T) {
	c, listing := stuckHelper(t)
	first := helperOf(context.Background(), c)
	releasing(t, c, listing, first)
	select {
	case <-listing.asked:
	case <-time.After(helperWithin):
		t.Fatal("the helper model was never looked up in the provider's listing")
	}
	ctx, stop := context.WithCancel(context.Background())
	second := helperOf(ctx, c)
	stop()
	select {
	case <-second:
	case <-time.After(helperWithin):
		t.Fatal("a caller waiting on another caller's listing read never ended at its context")
	}
	select {
	case model := <-first:
		t.Fatalf("the caller reading the listing returned %q while the listing was still blocked", model)
	default:
	}
}

// The caller whose lookup starts the read of the provider's listing ends when its context ends, the listing still blocked: a session that
// stops never waits on a provider that does not answer its model listing
func TestHelperEndsAtItsContextWhileItsOwnListingReadIsBlocked(t *testing.T) {
	c, listing := stuckHelper(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := helperOf(ctx, c)
	releasing(t, c, listing, done)
	select {
	case <-listing.asked:
	case <-time.After(helperWithin):
		t.Fatal("the helper model was never looked up in the provider's listing")
	}
	stop()
	select {
	case <-done:
	case <-time.After(helperWithin):
		t.Fatal("Helper never ended at its context while the provider's listing was blocked")
	}
}

// Wire whose answer reports a stretch spent reading the prompt and one piece of the reply, each through what the call handed it
type reenteringWire struct {
	ctx context.Context
}

func (w *reenteringWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeChatCompletions: func(route provider.Route) (provider.Client, error) {
		return &reenteringCall{wire: w, route: route}, nil
	}}
}

type reenteringCall struct {
	wire  *reenteringWire
	route provider.Route
}

func (c *reenteringCall) Route() provider.Route { return c.route }

func (c *reenteringCall) Stream(ctx context.Context, _ *provider.Request, fn provider.StreamFunc) (*provider.Response, error) {
	c.wire.ctx = ctx
	if hear := transport.Reading(ctx); hear != nil {
		hear(time.Millisecond)
	}
	if err := fn(provider.StreamEvent{Kind: provider.EventTextDelta, Text: "ok"}); err != nil {
		return nil, err
	}
	return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT, Text: "ok"}}, nil
}

// A progress callback that calls back into the call, here the clock of the prompt's reading, from a stretch of reading and from a piece of
// the reply, does not deadlock: the call tells its progress after it let its own lock go
func TestProgressThatCallsBackIntoTheCallDoesNotDeadlock(t *testing.T) {
	cfg := settled(t, nil)
	wire := &reenteringWire{}
	wires := &transport.Registry{}
	wires.Register(wire)
	c := &Client{Tasks: &Registry{}, Config: cfg, Providers: &provider.Registry{}, Transports: wires, Main: mainRoute}
	told, inside := 0, false
	progress := func() {
		if inside {
			return
		}
		inside = true
		if hear := transport.Reading(wire.ctx); hear != nil {
			hear(time.Millisecond)
		}
		inside = false
		told++
	}
	type asked struct {
		answer Answer
		err    error
	}
	done := make(chan asked, 1)
	go func() {
		answer, err := c.Ask(context.Background(), Request{Task: "mcp", Messages: Prompt("", "Say ok."), Progress: progress})
		done <- asked{answer, err}
	}()
	select {
	case got := <-done:
		if got.err != nil || got.answer.Text != "ok" {
			t.Fatalf("the call gave %q and %v", got.answer.Text, got.err)
		}
	case <-time.After(helperWithin):
		t.Fatal("a progress callback that calls back into the call deadlocked it")
	}
	if told < 2 {
		t.Errorf("progress was told %d times, want once for the reading and once for the piece of the reply", told)
	}
}
