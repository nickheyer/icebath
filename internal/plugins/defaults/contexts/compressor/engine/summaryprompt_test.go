package engine

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/auxiliary"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// promptWire is a helper model wire that keeps the messages of every call, tells entered each call started, and answers a summary once
// release is closed, the end of the call's context when that comes first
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

// prompts returns the messages of each call, in order
func (w *promptWire) prompts() [][]*sessionsv1.Message {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.sent)
}

// promptCall is one client the prompt wire makes for a route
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

// The record of a summary call carries the rough size of the prompt the summarising model was sent, taken as the call went out: the
// summariser reads each picture of the transcript as a label, so the prompt carries none and a price an image learns while the call runs
// moves nothing of it (owner's item 4: summary.go's prompt estimate at the engine's price; upstream image parts collapse to [image] for the
// summariser, agent/context_compressor.py:1555-1561, and aux_prompt_tokens is estimate_messages_tokens_rough of the prompt messages,
// agent/context_compressor_telemetry.py:83)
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
		t.Fatal("the summarising model was never called")
	}
	cost.Set(900)
	close(wire.release)
	got := compressionReturned(t, done)
	if got.err != nil || got.result == nil {
		t.Fatalf("the summary returned %v with %v", got.err, got.result)
	}
	prompts := wire.prompts()
	last := prompts[len(prompts)-1]
	if n := contexts.Pictures(last); n != 0 {
		t.Errorf("the summarising model was sent %d pictures", n)
	}
	labelled := false
	for _, m := range last {
		labelled = labelled || strings.Contains(contexts.Text(m), "[image]")
	}
	if !labelled {
		t.Error("the summarising model was sent no label for the pictures it read")
	}
	if want := contexts.Estimate(last, 4000, nil); got.result.Record.AuxPrompt != want {
		t.Errorf("the record sizes the summary's prompt at %d tokens, not the %d of the prompt sent", got.result.Record.AuxPrompt, want)
	}
}
