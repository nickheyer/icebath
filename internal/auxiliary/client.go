package auxiliary

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// quarantineTTL is how long the calls skip a fallback route after a failure that passes with time
const quarantineTTL = time.Minute

// Client calls helper tasks for one session or job on the profile providers. The agent creates a Client for each turn, and the Client
// follows the session main model.
type Client struct {
	Tasks       *Registry
	Config      *config.Config
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Main is the session main model, where the Automatic choice and the session provider start. Its model is empty when the session has
	// no usable model
	Main provider.Route
	// Chosen reports whether the user chose the main provider, rather than icebath taking the first connected provider
	Chosen bool
	// ImageInput sets how images reach the main model: auto, native or text
	ImageInput string
	// Fallbacks lists the main model fallback chain. When icebath picks the task route, a call tries these entries after the task chain
	Fallbacks []target.Target
	// Seat has the session request accounts, and a call on the same provider uses them too. Seat is nil outside a session
	Seat *credentials.Seat
	// Scope is the provider cache scope that the session requests share. Every call carries it, like the session requests. Scope is empty
	// outside a session
	Scope string
	// Used receives the tokens that each answered call took, with the task and the route behind the call. Used is nil when no caller
	// counts the tokens
	Used func(task string, route provider.Route, usage provider.Usage)
	// Waiting receives the line to show while a call waits before a retry, for example during an overload that the provider reports, and
	// then an empty line when the call continues. Waiting is nil when no caller watches the calls
	Waiting func(line string)
	// DataUse is the floor of data use limits the session's content asks of every provider, such as no_training, which every call of the
	// session carries since its prompt is built from that content. Empty outside a session
	DataUse []string
	// gained holds the data use limits the session's content took on since the Client was made, such as a result of this step's tools,
	// which every later call carries beside DataUse
	gained struct {
		mu   sync.Mutex
		uses []string
	}
}

// Read adds the data use limits of content the session took on while the Client serves it, which every later call carries
func (c *Client) Read(uses []string) {
	if c == nil || len(uses) == 0 {
		return
	}
	c.gained.mu.Lock()
	defer c.gained.mu.Unlock()
	c.gained.uses = dataUse(nil, c.gained.uses, uses)
}

// The limits Read added so far
func (c *Client) taken() []string {
	c.gained.mu.Lock()
	defer c.gained.mu.Unlock()
	return slices.Clone(c.gained.uses)
}

// Request is one task call
type Request struct {
	Task     string
	Messages []*sessionsv1.Message
	// Model replaces the task model
	Model     string
	MaxTokens int
	// Temperature is the sampling temperature. The call leaves it out for models that refuse a temperature
	Temperature *float64
	// Format asks for a reply in one JSON value that follows the schema. A route with structured output gets the format, and another
	// route gets the request in words. The call reads the value out of the answer and checks it against the schema, and an answer that
	// does not fit goes back once to be mended
	Format *provider.Format
	// Tools lists the functions that the model may call, as function definitions in the provider.Request form. A call with no tools gets
	// an answer in text only, and a route with a model that has no tool support refuses a call with tools
	Tools []map[string]any
	// Timeout limits how long a call may go without output, over the task timeout
	Timeout time.Duration
	// Extra has request fields that go over the task extra fields
	Extra map[string]any
	// Reasoning replaces the task reasoning effort, for example none to keep a title model from thinking first. The task effort applies
	// when Reasoning is nil
	Reasoning *string
	// Main runs the call only on the session main model, regardless of the task settings, for a task that failed on its own model
	Main bool
	// Entry runs the call only on this "<provider id>:<model>" pair in the profile, regardless of the task settings, for example an entry
	// in the task fallback chain
	Entry string
	// Progress hears about each new piece in the streamed reply, and each stretch a server spends reading the prompt, for a caller that
	// gives up on a stalled call
	Progress func()
	// Reading hears each stretch a server spends reading the prompt before it answers, for a caller whose own deadline that time pushes
	// back, such as a compression. The call's own time limits are pushed back by it whether or not Reading is set
	Reading func(spent time.Duration)
	// For identifies the caller behind a call on a shared task, for example the extension that asks through the extensions task. The call
	// tokens also count toward that caller. For is empty when the task makes its own call
	For string
	// Raw returns the answer as the model wrote it: no schema check and no mend, Text the reply's text alone and Reasoning its reasoning,
	// for a caller that reads the reply itself, such as a title that falls back to prose. The Format still goes to the provider
	Raw bool
	// DataUse lists the data use limits the content the prompt was built from asks of the provider, such as zero_retention, over those its
	// messages carry and the session's floor
	DataUse []string
	// The route the call runs on alone, as the caller resolved it, with no task route and no fallback, such as a session's own route for a
	// one-shot. nil for the task's routes
	route *provider.Route
}

// Answer is the result from one call
type Answer struct {
	Text string
	// Reasoning is the reasoning the model gave with the reply that answered, empty when it gave none
	Reasoning string
	// Calls lists the tool calls in the model answer, beside the text or instead of the text
	Calls []*sessionsv1.ToolCall
	// Finish is the reason the model stopped, for example length for a reply cut off at the output cap
	Finish string
	// Model is the model that served the call according to the provider, which a router may pick. Model is empty when the provider did
	// not identify a model
	Model string
	// Route is the route that answered
	Route provider.Route
	// Failed is the route that failed before another route answered, and Failure is the reason. Failed has no model when no route failed
	Failed  provider.Route
	Failure string
	// Usage has the tokens that the answering call took. Usage is empty when the route did not report them
	Usage provider.Usage
}

// Prompt returns the messages for a call: a system prompt, then a prompt with the images or videos it covers
func Prompt(system, prompt string, media ...*sessionsv1.Media) []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	if system != "" {
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: system})
	}
	return append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: prompt, Media: media})
}

// candidate is one route that a call can take. refused is why the provider that the task sets can't take the call now, nil for a route
// that a call is sent on: a call on a refused route fails at once and moves on the way a refused request does
type candidate struct {
	route   provider.Route
	refused *Unavailable
}

// Complete returns the answer text from the task model. A failed call is retried where a retry can help, then falls back along the task
// routes. When every route fails, the error comes from the first failure
func (c *Client) Complete(ctx context.Context, request Request) (string, error) {
	answer, err := c.Ask(ctx, request)
	return answer.Text, err
}

// Ask returns the task model answer to the request, with the route that answered and the route that failed before it. A call is retried
// and falls back like a Complete call. A call pinned to the main model or to an entry runs only there
func (c *Client) Ask(ctx context.Context, request Request) (Answer, error) {
	if request.Format != nil {
		if err := schema.Check(request.Format.Schema); err != nil {
			return Answer{}, fmt.Errorf("The answer schema can't be read: %s.", strings.TrimSuffix(err.Error(), "."))
		}
	}
	// The auxiliary hooks see every attempt on every route as one request, and the caller hears the prompt reading of each of them
	ctx = transport.WithReading(withAuxCall(ctx), request.Reading)
	task := c.task(request.Task)
	s := c.settings(task)
	if request.route != nil {
		answer, _, err := c.attempt(ctx, task, s, candidate{route: *request.route}, request)
		return answer, err
	}
	if request.Main || request.Entry != "" {
		route, err := c.pinned(ctx, request)
		if err != nil {
			return Answer{}, err
		}
		answer, _, err := c.attempt(ctx, task, s, candidate{route: route}, request)
		return answer, err
	}
	routes, err := c.routes(ctx, task, s, request.Model)
	if err != nil {
		return Answer{}, err
	}
	primary := routes[0]
	answer, spent, err := c.attempt(ctx, task, s, primary, request)
	if err == nil || ctx.Err() != nil {
		return answer, err
	}
	onward, ok := c.onward(ctx, task, s, routes[1:], err, spent, request.Model)
	if !ok {
		return Answer{}, err
	}
	failed := []outage{c.struck(primary.route, err)}
	for _, next := range onward {
		if c.skips(next, failed) {
			continue
		}
		answer, spent, failure := c.attempt(ctx, task, s, next, request)
		if failure == nil || ctx.Err() != nil {
			answer.Failed, answer.Failure = primary.route, err.Error()
			return answer, failure
		}
		why := fallbackReason(failure, spent)
		if why == "" {
			return Answer{}, failure
		}
		struck := c.struck(next.route, failure)
		struck.reason = why
		failed = append(failed, struck)
		// The account status keeps a refusal for lack of credit and a refused sign-in, and the next route on the provider skips that
		// account. A failure that passes with time skips the part of the backend it struck for a while
		if passing(why) {
			c.learned().mark(c.Config.Profile(), struck, quarantineTTL)
		}
	}
	return Answer{}, err
}

// onward returns the routes that a call moves on to after its first route failed with the error, the rest of its routes first, in the
// order that it tries them. spent says a parameter rung changed the request before it failed. It returns false when no other route would
// do better. A refused sign-in on a route that the task sets moves on only along the task fallback chain, since the user named no other
// provider for the task
func (c *Client) onward(ctx context.Context, task Task, s settings, rest []candidate, err error, spent bool, model string) ([]candidate, bool) {
	reason := fallbackReason(err, spent)
	explicit := s.explicit()
	switch {
	case reason == "", explicit && reason == reasonAuth && len(s.chain) == 0:
		return nil, false
	case explicit && reason == reasonAuth:
		return slices.Concat(rest, c.chained(ctx, task, s)), true
	}
	return slices.Concat(rest, c.fallbacks(ctx, task, s, explicit, model)), true
}

// skips reports whether a call that met the failures moves past the candidate: the deployment of a route that the call tried, a backend
// that a failure struck along the part of it the failure is evidence against, or a backend out for a while after a recent failure
func (c *Client) skips(next candidate, failed []outage) bool {
	identity, _ := c.identity(next.route)
	return slices.ContainsFunc(failed, func(o outage) bool {
		return provider.SameDeployment(identity, o.identity) || o.covers(identity)
	}) || c.down(next)
}

// learned returns the lessons from every task call. The host keeps them
func (c *Client) learned() *learning {
	return c.Tasks.learned()
}

// resolver returns the one resolver that decides where work runs, on the client profile providers
func (c *Client) resolver() target.Resolver {
	return target.Resolver{Providers: c.Providers, Credentials: c.Credentials, Models: c.Tasks.catalog()}
}

// read reads the account for a call about to go out: the session account on a provider that the session uses, otherwise the provider
// choice
func (c *Client) read(ctx context.Context) target.Read {
	if c.Seat != nil {
		return c.resolver().Seated(ctx, c.Seat)
	}
	return c.resolver().Request(ctx)
}

// pinned returns the route for a pinned request: the session main model, or the entry that the request sets
func (c *Client) pinned(ctx context.Context, request Request) (provider.Route, error) {
	if request.Entry != "" {
		task := c.task(request.Task)
		route, err := c.entry(ctx, request.Entry, task.Vision)
		if unavailable, ok := errors.AsType[*Unavailable](err); ok {
			unavailable.Job = cmp.Or(task.Title, task.Name)
		}
		return route, err
	}
	main, ok := c.main(ctx, request.Model, false)
	if !ok {
		return provider.Route{}, errors.New("The session has no main model for the task.")
	}
	return main.route, nil
}

// Route returns the route that a task call is sent on first. When the provider that the task sets can't take the call now, it is the
// route that the call moves on to, and the error says why the provider can't take it when the call moves on to none
func (c *Client) Route(ctx context.Context, name string) (provider.Route, error) {
	task := c.task(name)
	s := c.settings(task)
	routes, err := c.routes(ctx, task, s, "")
	if err != nil {
		return provider.Route{}, err
	}
	first := routes[0]
	if first.refused == nil {
		return first.route, nil
	}
	if onward, ok := c.onward(ctx, task, s, routes[1:], first.refused, false, ""); ok {
		failed := []outage{c.struck(first.route, first.refused)}
		for _, next := range onward {
			if !c.skips(next, failed) {
				return next.route, nil
			}
		}
	}
	return provider.Route{}, first.refused
}

// Helper returns the side job model for the provider with the id, for a task without a model setting: the cheapest priced model in the
// provider listing that calls tools, otherwise the session main model on the session provider, otherwise the provider default model.
// Helper returns an empty string when the profile has no such provider or nothing is known about the provider models.
func (c *Client) Helper(ctx context.Context, id string) string {
	instance, ok := c.Providers.Instance(c.Config, id)
	if !ok {
		return ""
	}
	return c.helper(ctx, instance, c.viewed(instance), false)
}

// viewed returns the provider route for the session account, and renews nothing. On the session provider the route has the session
// main model, so a provider with no helper model runs side jobs on that model.
func (c *Client) viewed(instance provider.Instance) provider.Route {
	viewed, _ := c.Credentials.View(instance, "", c.Seat.AccountOn(instance.ID), nil)
	route := viewed.Route
	if c.Main.Provider == instance.ID && c.Main.Model != "" {
		route.Model = c.Main.Model
	}
	return route
}

// Chain lists the entries in the task fallback chain, each "<provider id>:<model>", in the order that a call tries them
func (c *Client) Chain(name string) []string {
	return c.settings(c.task(name)).chain
}

// Resolves reports whether the task has a model for its calls, as Route finds it
func (c *Client) Resolves(ctx context.Context, name string) bool {
	_, err := c.Route(ctx, name)
	return err == nil
}

// Pinned returns the route for a task call pinned to the entry, a "<provider id>:<model>" pair in the profile, the way a Request Entry
// pins a call. Pinned reads the stored route and renews nothing. The error explains the problem to the user when the profile has no such
// provider, the entry has no model or the provider can't take the call
func (c *Client) Pinned(name, entry string) (provider.Route, error) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, fmt.Errorf("%s does not match a provider and model in the profile %s. Write it as <provider id>:<model>.",
			entry, c.Config.Profile())
	}
	_, route, err := c.resolver().At(c.Config, target.Target{Provider: id, Model: model}, c.resolver().Viewed(c.Seat))
	return route, err
}

// task returns the registered task with the name, otherwise a bare task with that name
func (c *Client) task(name string) Task {
	if task, ok := c.Tasks.TaskOf(c.Config, name); ok {
		return task
	}
	return Task{Name: name}
}

// down reports whether the calls skip the candidate route while a recent failure of its backend lasts
func (c *Client) down(next candidate) bool {
	identity, _ := c.identity(next.route)
	reason, left, out := c.learned().out(c.Config.Profile(), identity)
	if out {
		log.Debug().Str("provider", next.route.Provider).Str("model", next.route.Model).Str("reason", reason).Dur("left", left).
			Msg("A helper route is skipped while a recent failure lasts")
	}
	return out
}

// routes returns the task routes in the order that a call tries them. The first route comes from the task settings
func (c *Client) routes(ctx context.Context, task Task, s settings, model string) ([]candidate, error) {
	model = cmp.Or(model, s.model)
	name := cmp.Or(s.provider, auxiliaryconfig.Auto)
	if name == auxiliaryconfig.Main {
		if c.Main.Provider == "" {
			return nil, c.none(task)
		}
		name = c.Main.Provider
	}
	if name == auxiliaryconfig.Auto {
		routes := c.auto(ctx, task, model)
		if len(routes) == 0 {
			routes = c.fallbacks(ctx, task, s, false, model)
		}
		if len(routes) > 0 {
			return routes, nil
		}
		return nil, c.none(task)
	}
	route, err := c.named(ctx, name, model, task.Vision, true)
	if err == nil {
		return []candidate{{route: route}}, nil
	}
	// A vision provider that cannot be reached gives way to a reachable vision provider
	if task.Vision {
		routes := c.auto(ctx, task, s.model)
		if len(routes) == 0 {
			routes = c.fallbacks(ctx, task, s, false, s.model)
		}
		if len(routes) > 0 {
			return routes, nil
		}
	}
	// A provider that is set and can't take the call now fails the call at once, and the call moves on the way a refused request does
	if unavailable, ok := errors.AsType[*Unavailable](err); ok {
		unavailable.Job = cmp.Or(task.Title, task.Name)
		return []candidate{{route: route, refused: unavailable}}, nil
	}
	if routes := c.chained(ctx, task, s); len(routes) > 0 {
		return routes, nil
	}
	return nil, err
}

// chained returns the routes for the entries of the task fallback chain that the profile can take, in the order of the chain
func (c *Client) chained(ctx context.Context, task Task, s settings) []candidate {
	var routes []candidate
	for _, entry := range s.chain {
		if route, err := c.entry(ctx, entry, task.Vision); err == nil {
			routes = append(routes, candidate{route: route})
		}
	}
	return routes
}

// auto returns the routes for a task when icebath picks: the session's main model, then for a vision task every other provider in the
// profile with a listed model that sees images.
func (c *Client) auto(ctx context.Context, task Task, model string) []candidate {
	var routes []candidate
	if main, ok := c.main(ctx, model, task.Vision); ok && !c.down(main) {
		if spec, _ := c.Providers.RouteSpec(main.route); !task.Vision || !spec.Blind && c.mayAnswer(ctx, main.route) {
			routes = append(routes, main)
		}
	}
	if !task.Vision {
		return routes
	}
	catalog := c.Tasks.catalog()
	if catalog == nil {
		return routes
	}
	for _, instance := range c.Providers.Instances(c.Config) {
		if !instance.Known || instance.ID == c.Main.Provider || instance.Spec.Blind {
			continue
		}
		viewed, err := c.Credentials.View(instance, "", c.Seat.AccountOn(instance.ID), nil)
		if err != nil {
			continue
		}
		seen, ok := catalog.VisionModel(ctx, c.Config, viewed.Route)
		if !ok {
			continue
		}
		if route, err := c.named(ctx, instance.ID, cmp.Or(model, seen), true, false); err == nil && !c.down(candidate{route: route}) {
			routes = append(routes, candidate{route: route})
		}
	}
	return routes
}

// mayAnswer reports whether the route model may see images: true unless the model is known to be blind
func (c *Client) mayAnswer(ctx context.Context, route provider.Route) bool {
	sees, known := c.Sees(ctx, route)
	return sees || !known
}

// main returns the session main model, or the task model when the task sets a model that the main provider serves. A vision task
// without a model uses the image model on the main provider: the main model when it sees images, otherwise the listed model that sees
// images. When Free models only is on, main rejects a non-local model with a price above zero, so automatic helpers and fallbacks never
// bill.
func (c *Client) main(ctx context.Context, model string, vision bool) (candidate, bool) {
	route := c.Main
	if route.Model == "" {
		return candidate{}, false
	}
	catalog := c.Tasks.catalog()
	if vision && model == "" && catalog != nil {
		seeing := route
		if c.Config.GetBool(auxiliaryconfig.FreeOnly) {
			if spec, ok := c.Providers.RouteSpec(route); !ok || !spec.Local {
				seeing.Model = ""
			}
		}
		if seen, ok := catalog.VisionModel(ctx, c.Config, seeing); ok {
			model = seen
		}
	}
	if model != "" && model != route.Model && c.serves(ctx, route, model) {
		route.Model = model
		if instance, ok := c.Providers.Instance(c.Config, route.Provider); ok {
			route.Mode = c.Credentials.Mode(ctx, instance, route)
		}
	}
	if !c.freeRoute(ctx, route) {
		return candidate{}, false
	}
	return candidate{route: route}, true
}

// freeRoute reports whether the route satisfies Free models only, which is always true while the setting is off.
func (c *Client) freeRoute(ctx context.Context, route provider.Route) bool {
	if !c.Config.GetBool(auxiliaryconfig.FreeOnly) {
		return true
	}
	if c.Providers != nil {
		if instance, ok := c.Providers.Instance(c.Config, route.Provider); ok {
			return c.free(ctx, instance, route) == nil
		}
		if spec, ok := c.Providers.RouteSpec(route); ok && spec.Local {
			return true
		}
	}
	catalog := c.Tasks.catalog()
	return catalog != nil && models.Free(catalog.Facts(ctx, c.Config, route).Price)
}

// serves reports whether the route provider serves the model: the provider listing has the model, or the listing is unreadable and the
// provider reply decides.
func (c *Client) serves(ctx context.Context, route provider.Route, model string) bool {
	catalog := c.Tasks.catalog()
	if catalog == nil {
		return true
	}
	rows, listed := catalog.Listing(ctx, c.Config, route, false)
	if !listed {
		return true
	}
	_, found := models.Find(rows, model)
	return found
}

// fallbacks returns the routes that a failed call tries next: the task fallback chain, then for a route that icebath picked, the session
// fallback models and, while the user chose no provider, any profile provider that can take the call. For a route that the task sets,
// the session main model follows the chain
func (c *Client) fallbacks(ctx context.Context, task Task, s settings, explicit bool, model string) []candidate {
	routes := c.chained(ctx, task, s)
	if explicit {
		if main, ok := c.main(ctx, "", false); ok && (!task.Vision || c.mayAnswer(ctx, main.route)) {
			routes = append(routes, main)
		}
		return routes
	}
	for _, next := range c.Fallbacks {
		route, err := c.named(ctx, next.Provider, next.Model, task.Vision, false)
		if err == nil && (!task.Vision || c.mayAnswer(ctx, route)) {
			routes = append(routes, candidate{route: route})
		}
	}
	if c.Chosen && c.Main.Model != "" && !c.Config.GetBool(auxiliaryconfig.FreeOnly) {
		return routes
	}
	return append(routes, c.discover(ctx, model, task.Vision)...)
}

// discover returns the profile providers for a task fallback when the user chose no provider: local servers first, then the first
// configured ready provider with a model for side jobs.
func (c *Client) discover(ctx context.Context, model string, vision bool) []candidate {
	var routes []candidate
	add := func(id, model string) {
		if route, err := c.named(ctx, id, model, vision, false); err == nil {
			routes = append(routes, candidate{route: route})
		}
	}
	instances := c.Providers.Instances(c.Config)
	for _, instance := range instances {
		if !instance.Spec.Local || !instance.Known {
			continue
		}
		if catalog := c.Tasks.catalog(); model == "" && catalog != nil {
			add(instance.ID, catalog.DefaultModel(c.Config, instance))
			continue
		}
		add(instance.ID, model)
	}
	for _, instance := range instances {
		if !instance.Known || !instance.Spec.Keyed() || instance.Spec.Local {
			continue
		}
		if _, err := c.Credentials.View(instance, "", "", nil); err != nil {
			continue
		}
		before := len(routes)
		add(instance.ID, model)
		if len(routes) > before {
			break
		}
	}
	return routes
}

// entry returns the route for a fallback chain entry, "<provider id>:<model>". The error says why the entry can't take the call
func (c *Client) entry(ctx context.Context, entry string, vision bool) (provider.Route, error) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, fmt.Errorf("%s does not match a provider and model in the profile %s. Write it as <provider id>:<model>.",
			entry, c.Config.Profile())
	}
	return c.named(ctx, id, model, vision, false)
}

// named returns the route to the profile provider with the id. When the model is empty, named takes the provider helper model, then the
// session main model when mainModel allows it.
func (c *Client) named(ctx context.Context, id, model string, vision, mainModel bool) (provider.Route, error) {
	instance, ok := c.Providers.Instance(c.Config, id)
	if !ok {
		return provider.Route{}, fmt.Errorf("The profile %s has no provider %s. Add it in /providers, or pick another for the job under "+
			"Helper models in /settings.", c.Config.Profile(), id)
	}
	if model == "" {
		model = c.helper(ctx, instance, c.viewed(instance), vision)
	}
	if model == "" && mainModel && c.Main.Provider == instance.ID {
		model = c.Main.Model
	}
	if model == "" {
		return provider.Route{}, fmt.Errorf("No model is set for %s. Pick a model for the job under Helper models in /settings.",
			instance.Label())
	}
	_, route, err := c.resolver().At(c.Config, target.Target{Provider: instance.ID, Model: model}, c.read(ctx))
	if unready, ok := errors.AsType[*credentials.Unready](err); ok {
		return route, &Unavailable{Provider: instance.ID, Cause: unready}
	}
	if err != nil {
		return route, err
	}
	if err := c.free(ctx, instance, route); err != nil {
		return provider.Route{}, err
	}
	// Model guards judge a helper model like any model that the settings pick, with no user there to ask
	if err := c.Tasks.catalog().Unattended(ctx, c.Config, route, ""); err != nil {
		return route, err
	}
	return route, nil
}

// helper returns the side job model for a provider on the account route when the task model is empty. For an image job it is the listed
// model that sees images. Otherwise it is the cheapest listed model that calls tools and accepts a long enough context, then the route
// model.
func (c *Client) helper(ctx context.Context, instance provider.Instance, route provider.Route, vision bool) string {
	catalog := c.Tasks.catalog()
	if catalog == nil {
		return route.Model
	}
	route.Spec = instance.Spec.Name
	if vision {
		seeing := route
		// With Free models only on, the route model gives way to the cheapest model that sees images
		if !instance.Spec.Local && c.Config.GetBool(auxiliaryconfig.FreeOnly) {
			seeing.Model = ""
		}
		if model, named := catalog.VisionModel(ctx, c.Config, seeing); named {
			return model
		}
	}
	return catalog.HelperModel(ctx, c.Config, route, "")
}

// free refuses a non-local model that the provider does not price at zero while Free models only is on.
func (c *Client) free(ctx context.Context, instance provider.Instance, route provider.Route) error {
	if instance.Spec.Local || !c.Config.GetBool(auxiliaryconfig.FreeOnly) {
		return nil
	}
	if catalog := c.Tasks.catalog(); catalog != nil && models.Free(catalog.Facts(ctx, c.Config, route).Price) {
		return nil
	}
	return fmt.Errorf("Free models only is on, but %s does not list %s as free, so it was skipped. Pick a free model under Helper models in "+
		"/settings, or turn off Free models only there.", instance.Label(), route.Model)
}

// A helper job whose provider is set but can't take the call now, with the provider's reason
type Unavailable struct {
	// Job is the job title, and Provider the id of the provider in the profile
	Job, Provider string
	// Why the provider can't take it, with what stops it
	Cause *credentials.Unready
}

func (e *Unavailable) Error() string {
	job := "the job"
	if e.Job != "" {
		job = "the helper job " + e.Job
	}
	reason := e.Provider + " can't take the call now."
	if e.Cause != nil {
		reason = strs.Full(e.Cause.Text)
	}
	return reason + " Or pick another model for " + job + " under Helper models in /settings."
}

func (e *Unavailable) Unwrap() error {
	if e.Cause == nil {
		return nil
	}
	return e.Cause
}

// The provider's own reason in one line: the short words of what stops it, otherwise its first line, otherwise that it can't take the call
func (e *Unavailable) Reason() string {
	if e.Cause == nil {
		return e.Provider + " can't take the call now"
	}
	return cmp.Or(e.Cause.Short, strs.Line(e.Cause.Text), e.Provider+" can't take the call now")
}

// What stops the provider: setup when no reason was given
func (e *Unavailable) stop() credentials.Stop {
	if e.Cause == nil {
		return credentials.StopUnset
	}
	return e.Cause.Stop
}

// NoProvider is the refusal for a helper job that no provider can do
type NoProvider struct {
	// Job is the job title
	Job string
	// Profile names the profile when it is not the default one
	Profile string
	// Why the settings the profile reads are served from a fallback rather than from their file, nil while they read and parse
	Settings error
	// The profile has no provider of its own, turned off or not, as far as settings that read and parse tell
	bare bool
}

// none returns the refusal for a helper job that no provider of the profile can do
func (c *Client) none(task Task) *NoProvider {
	refusal := &NoProvider{Job: cmp.Or(task.Title, task.Name), Settings: misread(c.Config)}
	if name := c.Config.Profile(); name != "" && name != profile.Default {
		refusal.Profile, refusal.bare = name, len(c.Providers.Every(c.Config)) == 0
	}
	return refusal
}

// Why the profile's own settings, then those every profile shares, are served from a fallback rather than from their file, nil while
// both read and parse
func misread(cfg *config.Config) error {
	if cfg.Profile() != "" {
		if failure := cfg.Failed(false); failure != nil {
			return failure
		}
	}
	return cfg.Failed(true)
}

func (e *NoProvider) Error() string {
	job := "this helper job"
	if e.Job != "" {
		job = "the helper job " + e.Job
	}
	text := "No provider can do " + job + ". Connect a provider in /providers, or pick a model for the job under Helper models in /settings."
	switch {
	case e.Profile != "" && e.bare && e.Settings == nil:
		text = "No provider can do " + job + ". The profile " + e.Profile + " has no provider of its own yet, and each profile picks its " +
			"own: add one in /providers on this profile, or pick a model for the job under Helper models in /settings."
	case e.Profile != "":
		text = "No provider of the profile " + e.Profile + " can do " + job + ". Connect a provider in /providers on this profile, or pick " +
			"a model for the job under Helper models in /settings."
	}
	if e.Settings != nil {
		text += " " + strs.Full(e.Settings.Error())
	}
	return text
}

func (e *NoProvider) Unwrap() error { return e.Settings }
