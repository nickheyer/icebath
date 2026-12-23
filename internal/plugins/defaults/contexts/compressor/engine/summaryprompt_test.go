package engine

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/auxiliary"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// promptWire is an auxiliary transport double that captures sent prompt messages and blocks until released.
type promptWire struct {
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	sent    [][]*sessionsv1.Message
}

func (w *promptWire) Factories() map[provider.APIMode]provider.Factory {
	return map[provider.APIMode]provider.Factory{provider.ModeAnthropicMessages: func(route provider.Route) (provider.Client, error) {
		return promptCall{wire: w, route: route}, nil
	}}
}

// prompts returns a copy of all captured request message slices.
func (w *promptWire) prompts() [][]*sessionsv1.Message {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.sent)
}

// promptCall is a provider.Client backed by promptWire.
type promptCall struct {
	wire  *promptWire
	route provider.Route
}

func (c promptCall) Route() provider.Route { return c.route }

func (c promptCall) Stream(ctx context.Context, request *provider.Request, _ provider.StreamFunc) (*provider.Response, error) {
	c.wire.mu.Lock()
	c.wire.sent = append(c.wire.sent, slices.Clone(request.Messages))
	c.wire.mu.Unlock()
	c.wire.entered <- struct{}{}
	select {
	case <-c.wire.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &provider.Response{FinishReason: "stop", Message: &sessionsv1.Message{Role: sessionsv1.Role_ROLE_ASSISTANT,
		Text: "## Goal\nFind why the deploy fails.\n\n## Progress\nThe charts show the queue backing up at noon and draining after the restart."}}, nil
}

// Verify that AuxPrompt records the prompt estimate captured at dispatch (with images collapsed to [image] labels),
// unaffected by subsequent live ImageCost changes while the call is in flight.
func TestTheSummaryRecordSizesThePromptAsItWasSent(t *testing.T) {
	t.Parallel()
	cfg := config.New(t.TempDir())
	contextsconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	settings := cfg.In("default")
	wire := &promptWire{entered: make(chan struct{}, 8), release: make(chan struct{})}
	wires := &transport.Registry{}
	wires.Register(wire)
	cost := &contexts.ImageCost{}
	cost.Set(4000)
	var registry contexts.Registry
	Register(&registry)
	engine := registry.Kinds()[0].New()
	env := &contexts.Env{Config: settings, Session: "s1", Store: newGuardStore(), Route: provider.Route{Provider: "acme", Model: "big-1"},
		Window: 200_000, Image: cost, Aux: &auxiliary.Client{Tasks: &auxiliary.Registry{}, Config: settings, Providers: &provider.Registry{},
			Transports: wires, Main: provider.Route{Provider: "acme", Model: "fast-1", Mode: provider.ModeAnthropicMessages}}}
	engine.Bind(env)
	transcript := lockTranscript()
	for _, at := range []int{2, 4, 6} {
		transcript[at].Media = []*sessionsv1.Media{{MimeType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}}}
	}
	done := compressAside(t.Context(), engine, env, &contexts.Request{Messages: transcript, Tokens: 150_000})
	select {
	case <-wire.entered:
	case <-time.After(lockWait):
		t.Fatal("summary model was never called")
	}
	cost.Set(900)
	close(wire.release)
	got := compressionReturned(t, done)
	if got.err != nil || got.result == nil {
		t.Fatalf("Compress = (%v, %v)", got.result, got.err)
	}
	prompts := wire.prompts()
	last := prompts[len(prompts)-1]
	if n := contexts.Pictures(last); n != 0 {
		t.Errorf("summary prompt included %d raw images, want 0", n)
	}
	labelled := false
	for _, m := range last {
		labelled = labelled || strings.Contains(contexts.Text(m), "[image]")
	}
	if !labelled {
		t.Error("summary prompt missing [image] placeholder")
	}
	if want := contexts.Estimate(last, 4000, nil); got.result.Record.AuxPrompt != want {
		t.Errorf("AuxPrompt=%d, want %d", got.result.Record.AuxPrompt, want)
	}
}
