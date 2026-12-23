package auxiliary

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// helperWithin bounds every wait in these tests so stalled calls fail instead of hanging.
const helperWithin = 30 * time.Second

// stuckListing blocks model listing lookups until release is closed.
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

// stuckHelper returns a Client configured for provider "acme" with a blocking model listing.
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

// helperOf runs Helper in a goroutine and sends its return value to the returned channel.
func helperOf(ctx context.Context, c *Client) <-chan string {
	done := make(chan string, 1)
	go func() {
		done <- c.Helper(ctx, "acme")
		close(done)
	}()
	return done
}

// releasing unblocks stuckListing on cleanup and waits for in-flight listing writes to settle before TempDir removal.
func releasing(t *testing.T, c *Client, listing *stuckListing, out <-chan string) {
	t.Cleanup(func() {
		close(listing.release)
		select {
		case <-out:
		case <-time.After(helperWithin):
			t.Error("helper lookup did not return after releasing listing")
			return
		}
		c.Helper(context.Background(), "acme")
	})
}

// Verify a caller waiting on another caller's blocked listing exits promptly when its context is canceled.
func TestHelperEndsAtItsContextWhileAnotherReadsTheListing(t *testing.T) {
	c, listing := stuckHelper(t)
	first := helperOf(context.Background(), c)
	releasing(t, c, listing, first)
	select {
	case <-listing.asked:
	case <-time.After(helperWithin):
		t.Fatal("helper model lookup never started")
	}
	ctx, stop := context.WithCancel(context.Background())
	second := helperOf(ctx, c)
	stop()
	select {
	case <-second:
	case <-time.After(helperWithin):
		t.Fatal("second caller did not return after context cancellation")
	}
	select {
	case model := <-first:
		t.Fatalf("first caller returned %q while listing was still blocked", model)
	default:
	}
}

// Verify the initiating caller exits when its context is canceled even while the listing request remains blocked.
func TestHelperEndsAtItsContextWhileItsOwnListingReadIsBlocked(t *testing.T) {
	c, listing := stuckHelper(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := helperOf(ctx, c)
	releasing(t, c, listing, done)
	select {
	case <-listing.asked:
	case <-time.After(helperWithin):
		t.Fatal("helper model lookup never started")
	}
	stop()
	select {
	case <-done:
	case <-time.After(helperWithin):
		t.Fatal("Helper did not return after context cancellation while listing was blocked")
	}
}

// reenteringWire emits a prompt-reading update and one stream delta that invoke the registered callbacks.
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

// Verify a Progress callback that calls transport.Reading does not deadlock.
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
			t.Fatalf("unexpected call result: text=%q err=%v", got.answer.Text, got.err)
		}
	case <-time.After(helperWithin):
		t.Fatal("reentrant Progress callback deadlocked")
	}
	if told < 2 {
		t.Errorf("progress called %d times, want at least 2 (reading and stream delta)", told)
	}
}
