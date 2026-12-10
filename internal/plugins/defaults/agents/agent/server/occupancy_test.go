package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/contexts"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/sessions"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// occupancyEngine is the context engine the rig's session opens, of a kind of its own: it reports the status it is given with the window it
// is given, keeps every env it is bound with, and compresses as its scripted engine does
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

// report has the engine report the status given, with its window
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

// bound returns every env the engine was bound with, in order
func (e *occupancyEngine) bound() []*contexts.Env {
	e.bindMu.Lock()
	defer e.bindMu.Unlock()
	return append([]*contexts.Env(nil), e.binds...)
}

// occupancyRig is the agent rig whose session opens an occupancyEngine with a 128,000-token window, with the session's settings and the
// route its next request takes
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

// step binds the session's engine for a step of a turn on the rig's route, as a turn does before its model call, which reads the price of
// an image learned for the route once a turn
func (o *occupancyRig) step(t *testing.T) *contexts.Env {
	t.Helper()
	env := o.a.contextEnv(t.Context(), o.r, o.settings, o.instance, o.route, o.a.helpers(o.r, o.settings, o.route))
	if o.a.engine(o.r, env) != contexts.Engine(o.engine) {
		t.Fatal("the session did not open the rig's engine")
	}
	return env
}

// learn has the profile learn the price of an image on the rig's route from one observation, as a reply's usage teaches it
func (o *occupancyRig) learn(t *testing.T, observed int) int {
	t.Helper()
	learned, ok := o.a.models.Host().LearnImageCost(o.settings, o.route, observed)
	if !ok {
		t.Fatalf("an observation of %d tokens an image taught nothing", observed)
	}
	return learned
}

// history returns the messages the rig's session stores as the model reads them
func (o *occupancyRig) history(t *testing.T) []*sessionsv1.Message {
	t.Helper()
	history, err := o.store.Messages(t.Context(), o.r.sessionID(), sessions.Model)
	if err != nil {
		t.Fatal(err)
	}
	return history
}

// framed has the run hold the system prompt a turn built and the request it sent with the stored messages and the tool definitions, as a
// turn leaves them
func (o *occupancyRig) framed(t *testing.T, prompt string, definitions []map[string]any) {
	t.Helper()
	built := &system{text: prompt}
	request := &provider.Request{Model: o.route.Model, Config: o.settings, Tools: definitions,
		Messages: append(built.messages(o.route, o.route), sent(o.history(t))...)}
	o.r.mu.Lock()
	o.r.system = built
	o.r.mu.Unlock()
	o.r.keepSent(request, o.route)
}

// occupancy is the size of the session's context as each of its four readers gives it: the pressure that triggers a compression, the dial of
// the status line, /usage and /context
type occupancy struct {
	pressure, dial, usage, view int
}

// read reads the four, the pressure on the request a turn would send now: the system messages of the prompt the run holds, or of the last
// request once a compaction let go of the prompt, the stored messages and the tools of the last request
func (o *occupancyRig) read(t *testing.T) occupancy {
	t.Helper()
	ctx := t.Context()
	history := o.history(t)
	o.r.mu.Lock()
	built, last := o.r.system, o.r.sent
	o.r.mu.Unlock()
	var head []*sessionsv1.Message
	if built != nil {
		head = built.messages(o.route, o.route)
	} else {
		head = leadingSystem(last.request.Messages)
	}
	var out occupancy
	out.pressure, _ = o.r.pressure(history, noted(head, history), sent(history), last.request.Tools)
	out.dial, _, _, _ = o.a.dial(o.r)
	out.usage, _ = o.a.occupancy(ctx, o.r, history)
	view, err := o.a.ContextView(ctx, o.r.sessionID(), false)
	if err != nil {
		t.Fatal(err)
	}
	out.view = int(view.GetUsed())
	return out
}

// leadingSystem returns the system messages a request starts with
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

// agreed fails the test unless the four readers give one figure, and returns it
func (o occupancy) agreed(t *testing.T, when string) int {
	t.Helper()
	if o.dial != o.pressure || o.usage != o.pressure || o.view != o.pressure {
		t.Errorf("%s the pressure reads %d tokens, the dial %d, /usage %d and /context %d", when, o.pressure, o.dial, o.usage, o.view)
	}
	return o.pressure
}

// shown returns a message of the role with the text and the pictures given, each a small PNG
func shown(role sessionsv1.Role, text string, pictures int) *sessionsv1.Message {
	m := &sessionsv1.Message{Role: role, Text: text}
	for i := range pictures {
		m.Media = append(m.Media, &sessionsv1.Media{MimeType: "image/png", Data: fmt.Appendf(nil, "\x89PNG-%d", i)})
	}
	return m
}

// readFile is the definition of one tool the run's last request carried
var readFile = []map[string]any{{"type": "function", "function": map[string]any{"name": "read_file", "description": "Reads a file.",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{"path": map[string]any{"type": "string"}}}}}}

// The four readers of a session's context give one figure, priced at the image price the route learned: with no count of the provider's
// each is three pictures times the difference above the figure at the default price; with the provider's count of an earlier request each
// is that count with what came since priced at the learned price; and after a compaction let go of the run's prompt, before the next turn
// builds it again, each still counts the system messages the last request started with (owner's item 4: /context occupancy and the
// pressure priced alike; upstream agent/image_token_cost.py and _preflight_request_tokens, agent/turn_context.py:53, an anchor first and
// the request's estimate otherwise; test_residual_on_an_image_delta_teaches_the_per_image_cost, tests/agent/test_image_token_cost.py:31,
// "trigger and budget walk read the same bound value")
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
		t.Fatalf("the first observation of 4000 tokens an image was learned as %d", learned)
	}
	// The next turn reads the price the route learned
	o.r.begin()
	o.step(t)
	dear := o.read(t).agreed(t, "at the learned price")
	if want := flat + 3*(4000-provider.ImageTokens); dear != want {
		t.Errorf("at 4000 tokens an image the session of three pictures reads %d tokens, not %d", dear, want)
	}

	// The provider counted the request of the first exchange; the second came since with its picture
	history := o.history(t)
	anchor := contexts.Capture(20_000, 150, history[:2])
	o.a.anchor(o.r, anchor)
	counted := o.read(t).agreed(t, "on the provider's count")
	if want := 20_150 + contexts.Estimate(history[2:], 4000, nil); counted != want {
		t.Errorf("on the provider's count the session reads %d tokens, not the count with what came since at the learned price, %d",
			counted, want)
	}

	// A compaction keeps the newest picture and the newest reply
	o.engine.compress = func(context.Context, *contexts.Request) (*contexts.Result, error) {
		return &contexts.Result{Messages: []*sessionsv1.Message{shown(sessionsv1.Role_ROLE_USER, "Summary: an outage on two dashboards.", 1),
			shown(sessionsv1.Role_ROLE_ASSISTANT, reply, 0)}}, nil
	}
	env := o.step(t)
	out, err := o.a.compress(ctx, o.r, o.settings, env, o.engine, compressing{trigger: "cleanup", beside: true, idle: time.Minute,
		ceiling: time.Minute})
	if err != nil || !out.stored {
		t.Fatalf("the compaction came to %q (%v), not stored", out.reason, err)
	}
	o.r.mu.Lock()
	built := o.r.system
	o.r.mu.Unlock()
	if built != nil {
		t.Fatal("the compaction kept the run's prompt, which the next turn builds again")
	}
	after := o.read(t).agreed(t, "after the compaction")
	compacted := o.history(t)
	o.r.mu.Lock()
	last := o.r.sent
	o.r.mu.Unlock()
	head := noted(leadingSystem(last.request.Messages), compacted)
	if len(head) != 1 {
		t.Fatalf("the last request started with %d system messages, not the one prompt", len(head))
	}
	want := contexts.EstimateText(contexts.Text(head[0])) + contexts.Estimate(sent(compacted), 4000, nil) + contexts.Definitions(readFile)
	if after != want {
		t.Errorf("after the compaction the session reads %d tokens, not the %d of the last request's system prompt, the compacted messages "+
			"at the learned price and the tools", after, want)
	}
}

// A price the route learns from a reply's usage is the residual of the provider's count over the count before with the text since, shared
// among the pictures since: it reaches the session's engine through the price the run shares with it, without the engine being bound again,
// is kept for the model on its address and no other model, and the dial reads the next size at it. A price another session on the route
// learns is read at the next turn, and the dial reads a size at it again though neither the count nor the messages changed (owner's item 4,
// FX5 points 7 and 8; upstream calibrate_from_usage, agent/image_token_cost.py;
// test_residual_on_an_image_delta_teaches_the_per_image_cost, tests/agent/test_image_token_cost.py:31)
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
		t.Errorf("the engine bound before the reply prices an image at %d tokens, not the 4000 the reply taught", got)
	}
	if n := len(o.engine.bound()); n != binds {
		t.Errorf("the engine was bound %d more times to take the price up", n-binds)
	}
	host := o.a.models.Host()
	if cost, ok := host.ImageCost(o.settings, o.route); !ok || cost != 4000 {
		t.Errorf("the profile keeps %d (%v) tokens an image for the route, not 4000", cost, ok)
	}
	other := o.route
	other.Model = "slow-1"
	if cost, ok := host.ImageCost(o.settings, other); ok {
		t.Errorf("another model on the route learned %d tokens an image from this one's reply", cost)
	}

	// The next message brings one more picture, priced at the learned price on the new count
	if err := o.store.Append(ctx, o.id, shown(sessionsv1.Role_ROLE_ASSISTANT, "two screens", 0),
		shown(sessionsv1.Role_ROLE_USER, "and this", 1)); err != nil {
		t.Fatal(err)
	}
	grown := o.history(t)
	counted := int(textOnly+2*4000) + 40
	if dial, _, _, _ := o.a.dial(o.r); dial != counted+contexts.Estimate(grown[len(history)+1:], 4000, nil) {
		t.Errorf("after the price was learned the dial reads %d tokens, not the new count with the picture since at 4000, %d", dial,
			counted+contexts.Estimate(grown[len(history)+1:], 4000, nil))
	}

	// Another session on the route learns a lower price, which this session reads at its next turn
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
		t.Errorf("after the price changed the dial reads %d tokens, not %d: it kept the size worked out at the old price", dial,
			counted+contexts.Estimate(grown[len(history)+1:], lower, nil))
	}
}

// Nothing is learned from a reply whose messages since the provider's last count carry no picture, from one with no count before it to
// read the residual from, or from a residual below the least an image may cost: the session's price and the profile's stay as they were
// (upstream test_nothing_learned_without_images_or_anchor, tests/agent/test_image_token_cost.py:54)
func TestNothingIsLearnedWithoutPicturesACountOrAPlausibleResidual(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		// since are the messages after the count, anchored whether a count of the start is held, prompt the reply's count over the start's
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
