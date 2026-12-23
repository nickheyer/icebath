package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/contexts"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// occupancyEngine wraps scriptedEngine to record bound environments and report a fixed window status.
type occupancyEngine struct {
	*scriptedEngine
	window int
	bindMu sync.Mutex
	binds  []*contexts.Env
	status contexts.Status
}

func (e *occupancyEngine) Bind(env *contexts.Env) {
	e.bindMu.Lock()
	defer e.bindMu.Unlock()
	e.binds = append(e.binds, env)
}

func (e *occupancyEngine) Status() contexts.Status {
	e.bindMu.Lock()
	defer e.bindMu.Unlock()
	status := e.status
	status.Window = e.window
	return status
}

// report sets the status returned by Status.
func (e *occupancyEngine) report(status contexts.Status) {
	e.bindMu.Lock()
	defer e.bindMu.Unlock()
	e.status = status
}

func (e *occupancyEngine) Start(*contexts.Env)                 {}
func (e *occupancyEngine) End([]*sessionsv1.Message)           {}
func (e *occupancyEngine) Turn([]*sessionsv1.Message)          {}
func (e *occupancyEngine) Observe(*provider.Usage) bool        { return false }
func (e *occupancyEngine) Defer(int) bool                      { return false }
func (e *occupancyEngine) Maintain([]*sessionsv1.Message) bool { return false }

// bound returns all environments passed to Bind in order.
func (e *occupancyEngine) bound() []*contexts.Env {
	e.bindMu.Lock()
	defer e.bindMu.Unlock()
	return append([]*contexts.Env(nil), e.binds...)
}

// occupancyRig wires an Agent test rig with a 128,000-token occupancyEngine.
type occupancyRig struct {
	*ledgerRig
	r        *run
	engine   *occupancyEngine
	settings *config.Config
	instance provider.Instance
	route    provider.Route
}

func newOccupancyRig(t *testing.T) *occupancyRig {
	t.Helper()
	rig := ledgered(t, false)
	r := rig.run(t)
	engine := &occupancyEngine{scriptedEngine: &scriptedEngine{}, window: 128_000}
	rig.a.contexts.Register(engineKinds{{Name: "acme-engine", Title: "Acme engine", New: func() contexts.Engine { return engine }}})
	settings := rig.a.settings(r)
	instance, route, err := rig.a.currentBy(r, rig.a.viewing(r))
	if err != nil {
		t.Fatal(err)
	}
	return &occupancyRig{ledgerRig: rig, r: r, engine: engine, settings: settings, instance: instance, route: route}
}

// step binds the session's context engine for a turn step.
func (o *occupancyRig) step(t *testing.T) *contexts.Env {
	t.Helper()
	env := o.a.contextEnv(t.Context(), o.r, o.settings, o.instance, o.route, o.a.helpers(o.r, o.settings, o.route))
	if o.a.engine(o.r, env) != contexts.Engine(o.engine) {
		t.Fatal("the session did not open the rig's engine")
	}
	return env
}

// learn records an observed per-image token cost for the rig's route.
func (o *occupancyRig) learn(t *testing.T, observed int) int {
	t.Helper()
	learned, ok := o.a.models.Host().LearnImageCost(o.settings, o.route, observed)
	if !ok {
		t.Fatalf("LearnImageCost(%d) did not record a cost", observed)
	}
	return learned
}

// history returns the session's stored messages in model view.
func (o *occupancyRig) history(t *testing.T) []*sessionsv1.Message {
	t.Helper()
	history, err := o.store.Messages(t.Context(), o.r.sessionID(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	return history
}

// framed sets the run's active system prompt and last sent request.
func (o *occupancyRig) framed(t *testing.T, prompt string, definitions []map[string]any) {
	t.Helper()
	built := &system{text: prompt}
	request := &provider.Request{Model: o.route.Model, Config: o.settings, Tools: definitions,
		Messages: append(built.messages(o.settings, o.route, o.route), sent(o.history(t))...)}
	o.r.mu.Lock()
	o.r.system = built
	o.r.mu.Unlock()
	o.r.keepSent(request, o.route)
}

// occupancy holds token counts reported by pressure, dial, /usage, and /context.
type occupancy struct {
	pressure, dial, usage, view int
}

// read samples occupancy across all four readers.
func (o *occupancyRig) read(t *testing.T) occupancy {
	t.Helper()
	ctx := t.Context()
	history := o.history(t)
	o.r.mu.Lock()
	built, last := o.r.system, o.r.sent
	o.r.mu.Unlock()
	var head []*sessionsv1.Message
	if built != nil {
		head = built.messages(o.settings, o.route, o.route)
	} else {
		head = leadingSystem(last.request.Messages)
	}
	var out occupancy
	out.pressure, _ = o.r.pressure(history, noted(o.settings, o.route, head, history), sent(history), last.request.Tools)
	out.dial, _, _, _ = o.a.dial(o.r)
	out.usage, _ = o.a.occupancy(ctx, o.r, history)
	view, err := o.a.ContextView(ctx, o.r.sessionID(), false)
	if err != nil {
		t.Fatal(err)
	}
	out.view = int(view.GetUsed())
	return out
}

// leadingSystem returns the leading system messages from a request.
func leadingSystem(messages []*sessionsv1.Message) []*sessionsv1.Message {
	var out []*sessionsv1.Message
	for _, m := range messages {
		if m.GetRole() != sessionsv1.Role_ROLE_SYSTEM {
			break
		}
		out = append(out, m)
	}
	return out
}

// agreed asserts that all four occupancy readers match and returns the count.
func (o occupancy) agreed(t *testing.T, when string) int {
	t.Helper()
	if o.dial != o.pressure || o.usage != o.pressure || o.view != o.pressure {
		t.Errorf("%s the pressure reads %d tokens, the dial %d, /usage %d and /context %d", when, o.pressure, o.dial, o.usage, o.view)
	}
	return o.pressure
}

// shown constructs a message with text and dummy PNG attachments.
func shown(role sessionsv1.Role, text string, pictures int) *sessionsv1.Message {
	m := &sessionsv1.Message{Role: role, Text: text}
	for i := range pictures {
		m.Media = append(m.Media, &sessionsv1.Media{MimeType: "image/png", Data: fmt.Appendf(nil, "\x89PNG-%d", i)})
	}
	return m
}

// readFile is a sample tool definition for request sizing tests.
var readFile = []map[string]any{{"type": "function", "function": map[string]any{"name": "read_file", "description": "Reads a file.",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}}

// Verify that pressure, dial, /usage, and /context report identical token counts across default pricing, learned image pricing,
// anchored provider counts, and post-compaction state.
func TestTheFourReadersOfTheContextAgreeAtTheLearnedImagePrice(t *testing.T) {
	t.Parallel()
	o := newOccupancyRig(t)
	ctx := t.Context()
	reply := strings.Repeat("The chart shows the queue draining. ", 12)
	stored := []*sessionsv1.Message{
		shown(sessionsv1.Role_ROLE_USER, "What do these two dashboards show?", 2),
		shown(sessionsv1.Role_ROLE_ASSISTANT, strings.Repeat("Both show the same outage. ", 12), 0),
		shown(sessionsv1.Role_ROLE_USER, "And this one from today?", 1),
		shown(sessionsv1.Role_ROLE_ASSISTANT, reply, 0),
	}
	if err := o.store.Append(ctx, o.id, stored...); err != nil {
		t.Fatal(err)
	}
	o.step(t)
	o.framed(t, "You are a careful agent that reads dashboards.", readFile)
	flat := o.read(t).agreed(t, "at the default price")

	learned := o.learn(t, 4000)
	if learned != 4000 {
		t.Fatalf("learned image cost = %d, want 4000", learned)
	}
	// Verify the next turn picks up the learned image cost.
	o.r.begin()
	o.step(t)
	dear := o.read(t).agreed(t, "at the learned price")
	if want := flat + 3*(4000-provider.ImageTokens); dear != want {
		t.Errorf("at 4000 tokens an image the session of three pictures reads %d tokens, not %d", dear, want)
	}

	// Anchor the first exchange with a provider count and leave the second uncounted.
	history := o.history(t)
	anchor := contexts.Capture(20_000, 150, history[:2])
	o.a.anchor(o.r, anchor)
	counted := o.read(t).agreed(t, "on the provider's count")
	if want := 20_150 + contexts.Estimate(history[2:], 4000, nil); counted != want {
		t.Errorf("anchored occupancy = %d tokens, want %d", counted, want)
	}

	// Compact history, keeping one image and reply.
	o.engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
		return &contexts.Result{Messages: []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "Summary: an outage on two dashboards.", 1),
			shown(sessionsv1.Role_ROLE_ASSISTANT, reply, 0)}}, nil
	}
	env := o.step(t)
	out, err := o.a.compress(ctx, o.r, o.settings, env, o.engine, compressing{trigger: "cleanup", beside: true, idle: time.Minute,
		ceiling: time.Minute})
	if err != nil || !out.stored {
		t.Fatalf("compaction failed: reason=%q err=%v", out.reason, err)
	}
	o.r.mu.Lock()
	built := o.r.system
	o.r.mu.Unlock()
	if built != nil {
		t.Fatal("compaction did not clear r.system")
	}
	after := o.read(t).agreed(t, "after the compaction")
	compacted := o.history(t)
	o.r.mu.Lock()
	last := o.r.sent
	o.r.mu.Unlock()
	head := noted(o.settings, o.route, leadingSystem(last.request.Messages), compacted)
	if len(head) != 1 {
		t.Fatalf("leading system messages = %d, want 1", len(head))
	}
	want := contexts.EstimateText(contexts.Text(head[0])) + contexts.Estimate(sent(compacted), 4000, nil) + contexts.Definitions(readFile)
	if after != want {
		t.Errorf("post-compaction occupancy = %d tokens, want %d", after, want)
	}
}

// Verify that learned per-image costs propagate to the bound engine, route host cache, and dial without rebinding.
func TestALearnedPriceReachesTheEngineAndTheDial(t *testing.T) {
	t.Parallel()
	o := newOccupancyRig(t)
	ctx := t.Context()
	start := []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "start", 0), shown(sessionsv1.Role_ROLE_ASSISTANT, "ok", 0)}
	if err := o.store.Append(ctx, o.id, start...); err != nil {
		t.Fatal(err)
	}
	env := o.step(t)
	o.framed(t, "You are a careful agent.", nil)
	o.a.anchor(o.r, contexts.Capture(10_000, 5, o.history(t)))
	if err := o.store.Append(ctx, o.id, shown(sessionsv1.Role_ROLE_USER, "look", 1), shown(sessionsv1.Role_ROLE_ASSISTANT, "looking", 0),
		shown(sessionsv1.Role_ROLE_USER, "look", 1)); err != nil {
		t.Fatal(err)
	}
	history := o.history(t)
	if before, _, _, _ := o.a.dial(o.r); before != 10_005+contexts.Estimate(history[2:], provider.ImageTokens, nil) {
		t.Errorf("before a price is learned the dial reads %d tokens", before)
	}
	binds := len(o.engine.bound())

	textOnly := 10_005 + contexts.Estimate(history[2:], 0, nil)
	o.a.observe(o.r, o.engine, &provider.Usage{Input: int64(textOnly + 2*4000), Output: 40}, history)
	if got := env.Image.Tokens(); got != 4000 {
		t.Errorf("engine image cost = %d, want 4000", got)
	}
	if n := len(o.engine.bound()); n != binds {
		t.Errorf("engine re-bound %d times, want 0", n-binds)
	}
	host := o.a.models.Host()
	if cost, ok := host.ImageCost(o.settings, o.route); !ok || cost != 4000 {
		t.Errorf("ImageCost = (%d, %v), want (4000, true)", cost, ok)
	}
	other := o.route
	other.Model = "slow-1"
	if cost, ok := host.ImageCost(o.settings, other); ok {
		t.Errorf("unexpected ImageCost %d for unrelated model", cost)
	}

	// Append another image and verify dial uses the learned cost.
	if err := o.store.Append(ctx, o.id, shown(sessionsv1.Role_ROLE_ASSISTANT, "two screens", 0),
		shown(sessionsv1.Role_ROLE_USER, "and this", 1)); err != nil {
		t.Fatal(err)
	}
	grown := o.history(t)
	counted := int(textOnly+2*4000) + 40
	if dial, _, _, _ := o.a.dial(o.r); dial != counted+contexts.Estimate(grown[len(history)+1:], 4000, nil) {
		t.Errorf("dial = %d tokens, want %d", dial,
			counted+contexts.Estimate(grown[len(history)+1:], 4000, nil))
	}

	// Learn a lower cost from another session and verify the next turn adopts it.
	lower := o.learn(t, 64)
	if want := 4000 + (64-4000)/2; lower != want {
		t.Fatalf("an observation of 64 after 4000 was learned as %d, not %d", lower, want)
	}
	o.r.begin()
	o.step(t)
	if got := env.Image.Tokens(); got != lower {
		t.Errorf("the engine prices an image at %d tokens after the next turn read %d", got, lower)
	}
	if dial, _, _, _ := o.a.dial(o.r); dial != counted+contexts.Estimate(grown[len(history)+1:], lower, nil) {
		t.Errorf("dial = %d tokens after cost update, want %d", dial,
			counted+contexts.Estimate(grown[len(history)+1:], lower, nil))
	}
}

// Verify no image cost is learned without images, a prior anchor, or a plausible residual.
func TestNothingIsLearnedWithoutPicturesACountOrAPlausibleResidual(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// since: messages after anchor. anchored: whether to seed an anchor. prompt: input token delta.
		since    []*sessionsv1.Message
		anchored bool
		prompt   int
	}{
		{name: "no picture since the count", since: []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "no image here", 0)}, anchored: true,
			prompt: 50_000},
		{name: "no count before the reply", since: []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "no image here", 0),
			shown(sessionsv1.Role_ROLE_USER, "look", 1)}, prompt: 50_000},
		{name: "a residual below the least price", since: []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "look", 1)}, anchored: true,
			prompt: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			o := newOccupancyRig(t)
			ctx := t.Context()
			if err := o.store.Append(ctx, o.id, shown(sessionsv1.Role_ROLE_USER, "start", 0), shown(sessionsv1.Role_ROLE_ASSISTANT, "ok", 0)); err != nil {
				t.Fatal(err)
			}
			env := o.step(t)
			o.framed(t, "You are a careful agent.", nil)
			if c.anchored {
				o.a.anchor(o.r, contexts.Capture(10_000, 5, o.history(t)))
			}
			if err := o.store.Append(ctx, o.id, c.since...); err != nil {
				t.Fatal(err)
			}
			history := o.history(t)
			textOnly := 10_005 + contexts.Estimate(history[2:], 0, nil)
			o.a.observe(o.r, o.engine, &provider.Usage{Input: int64(textOnly + c.prompt)}, history)
			if got := env.Image.Tokens(); got != provider.ImageTokens {
				t.Errorf("the session prices an image at %d tokens, not the default", got)
			}
			if cost, ok := o.a.models.Host().ImageCost(o.settings, o.route); ok {
				t.Errorf("the profile learned %d tokens an image", cost)
			}
		})
	}
}
