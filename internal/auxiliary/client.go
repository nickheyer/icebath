package auxiliary

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/internal/tools/schema"
	"github.com/nickheyer/icebath/v2/internal/transport"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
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
	// Progress hears about each new piece in the streamed reply, for a caller that gives up on a stalled call
	Progress func()
	// For identifies the caller behind a call on a shared task, for example the extension that asks through the extensions task. The call
	// tokens also count toward that caller. For is empty when the task makes its own call
	For string
}

// Answer is the result from one call
type Answer struct {
	Text string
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

// candidate is one route that a call can take
type candidate struct {
	route provider.Route
}

// key returns the provider id in the profile, which keys the lessons that the calls learn about the route
func (c candidate) key() string {
	return c.route.Provider
}

// same reports whether two candidates share the provider and the model
func (c candidate) same(other candidate) bool {
	return c.key() == other.key() && c.route.Model == other.route.Model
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
	// The auxiliary hooks see every attempt on every route as one request
	ctx = withAuxCall(ctx)
	task := c.task(request.Task)
	s := c.settings(task)
	if request.Main || request.Entry != "" {
		route, err := c.pinned(ctx, request)
		if err != nil {
			return Answer{}, err
		}
		return c.attempt(ctx, task, s, candidate{route: route}, request)
	}
	routes, err := c.routes(ctx, task, s, request.Model)
	if err != nil {
		return Answer{}, err
	}
	primary := routes[0]
	answer, err := c.attempt(ctx, task, s, primary, request)
	if err == nil || ctx.Err() != nil {
		return answer, err
	}
	reason := fallbackReason(err)
	explicit := s.explicit()
	if reason == "" || explicit && reason == reasonAuth && len(s.chain) == 0 {
		return Answer{}, err
	}
	tried := []candidate{primary}
	for _, next := range append(routes[1:], c.fallbacks(ctx, task, s, explicit, request.Model)...) {
		if slices.ContainsFunc(tried, next.same) || c.down(next) {
			continue
		}
		tried = append(tried, next)
		answer, failure := c.attempt(ctx, task, s, next, request)
		if failure == nil || ctx.Err() != nil {
			answer.Failed, answer.Failure = primary.route, err.Error()
			return answer, failure
		}
		why := fallbackReason(failure)
		if why == "" {
			return Answer{}, failure
		}
		// The account status keeps a refusal for lack of credit, and the next route on the provider skips that account
		if why == reasonRateLimit || why == reasonConnection || why == reasonInvalid {
			c.learned().mark(c.Config.Profile()+"/"+next.key(), why, quarantineTTL)
		}
	}
	return Answer{}, err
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
		route, ok := c.entry(ctx, request.Entry, c.task(request.Task).Vision)
		if !ok {
			return route, fmt.Errorf("%s does not match a provider and model in the profile %s. Write it as <provider id>:<model>.",
				request.Entry, c.Config.Profile())
		}
		return route, nil
	}
	main, ok := c.main(ctx, request.Model, false)
	if !ok {
		return provider.Route{}, errors.New("The session has no main model for the task.")
	}
	return main.route, nil
}

// Route returns the route that a task call tries first
func (c *Client) Route(ctx context.Context, name string) (provider.Route, error) {
	task := c.task(name)
	routes, err := c.routes(ctx, task, c.settings(task), "")
	if err != nil {
		return provider.Route{}, err
	}
	return routes[0].route, nil
}

// Helper returns the side job model for the provider with the id, for a task without a model setting: the cheapest priced model in the
// provider listing that calls tools, otherwise the session main model on the session provider, otherwise the provider default model.
// Helper returns an empty string when the profile has no such provider or nothing is known about the provider models.
func (c *Client) Helper(id string) string {
	instance, ok := c.Providers.Instance(c.Config, id)
	if !ok {
		return ""
	}
	return c.helper(context.Background(), instance, c.viewed(instance), false)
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

// Resolves reports whether the task has a model for its calls
func (c *Client) Resolves(ctx context.Context, name string) bool {
	task := c.task(name)
	_, err := c.routes(ctx, task, c.settings(task), "")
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

// down reports whether the calls skip the candidate route while a recent failure lasts
func (c *Client) down(next candidate) bool {
	_, _, out := c.learned().out(c.Config.Profile() + "/" + next.key())
	return out
}

// routes returns the task routes in the order that a call tries them. The first route comes from the task settings
func (c *Client) routes(ctx context.Context, task Task, s settings, model string) ([]candidate, error) {
	model = cmp.Or(model, s.model)
	name := cmp.Or(s.provider, auxiliaryconfig.Auto)
	if name == auxiliaryconfig.Main {
		if c.Main.Provider == "" {
			return nil, &NoProvider{Job: cmp.Or(task.Title, task.Name)}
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
		return nil, &NoProvider{Job: cmp.Or(task.Title, task.Name)}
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
	var routes []candidate
	for _, entry := range s.chain {
		if route, ok := c.entry(ctx, entry, task.Vision); ok {
			routes = append(routes, candidate{route: route})
		}
	}
	if len(routes) > 0 {
		return routes, nil
	}
	return nil, err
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
	var routes []candidate
	for _, entry := range s.chain {
		if route, ok := c.entry(ctx, entry, task.Vision); ok {
			routes = append(routes, candidate{route: route})
		}
	}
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

// entry returns the route for a fallback chain entry, "<provider id>:<model>"
func (c *Client) entry(ctx context.Context, entry string, vision bool) (provider.Route, bool) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, false
	}
	route, err := c.named(ctx, id, model, vision, false)
	return route, err == nil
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
	if err != nil {
		return route, missing(instance.Label(), instance.Spec)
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

// missing returns the error for a provider that the task sets and that can't take the call. The error uses the provider label that the
// user knows
func missing(name string, spec provider.Spec) error {
	if spec.Auth == provider.AuthOAuth {
		return fmt.Errorf("%s is set for this helper job, but it has no account that can be used. Sign in in /providers, or pick another "+
			"model for the job under Helper models in /settings.", name)
	}
	return fmt.Errorf("%s is set for this helper job, but it has no account that can be used. Add an account in /providers, or pick another "+
		"model for the job under Helper models in /settings.", name)
}

// NoProvider is the refusal for a helper job that no provider can do
type NoProvider struct {
	// Job is the job title
	Job string
}

func (e *NoProvider) Error() string {
	job := "this helper job"
	if e.Job != "" {
		job = "the helper job " + e.Job
	}
	return "No provider can do " + job + ". Connect a provider in /providers, or pick a model for the job under Helper models in /settings."
}
