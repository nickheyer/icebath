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

// How long a fallback that failed for a reason that passes is skipped
const quarantineTTL = time.Minute

// Client calls helper tasks for one session or job, using the profile's providers. The agent creates a Client for each turn, following
// the session's main model.
type Client struct {
	Tasks       *Registry
	Config      *config.Config
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Main model of the session, where automatic and the session's provider start. No model when the session has none it can use
	Main provider.Route
	// Whether the user chose the main provider, rather than icebath taking the first one connected
	Chosen bool
	// How images reach the main model: auto, native or text
	ImageInput string
	// Entries of the main model's fallback chain, tried after a task's own chain when icebath picks the task's route
	Fallbacks []target.Target
	// Accounts the session's requests go out on, which a call on the same provider takes too. nil for calls of no session
	Seat *credentials.Seat
	// Scope of the provider's caches the session's requests share, which every call carries, as the session's own requests carry it; empty
	// for calls of no session
	Scope string
	// Told of the tokens each call that answered took, by the task it ran for and the route it ran on. nil when nobody counts them
	Used func(task string, route provider.Route, usage provider.Usage)
	// Told the line to show while a call waits to be tried again, such as through an overload its provider reports, then an empty one once
	// it goes on. nil when nobody watches the calls
	Waiting func(line string)
}

// One call of a task
type Request struct {
	Task     string
	Messages []*sessionsv1.Message
	// Model over the task's own
	Model     string
	MaxTokens int
	// Sampling temperature, left out for models that refuse one
	Temperature *float64
	// Shape the reply must take: one JSON value that follows the schema, asked of a route by its own structured output where it takes one and
	// in words where it does not, read out of the answer and checked against the schema before it is answered, sent back once to be mended
	Format *provider.Format
	// Time a call may go without output, over the task's timeout
	Timeout time.Duration
	// Request fields over the task's own extra fields
	Extra map[string]any
	// Reasoning effort over the task's own, such as none to keep a model writing a title from thinking first. The task's when nil
	Reasoning *string
	// Runs on the session's main model alone, whatever the task's settings say, for a task whose own model failed it
	Main bool
	// Runs on this "<provider id>:<model>" of the profile alone, whatever the task's settings say, such as an entry of the task's fallback
	// chain
	Entry string
	// Told each time the reply streams more, for a caller that gives up a call that stalls
	Progress func()
	// Whom the call is made for under a task several share, such as the extension asking through the task of questions of extensions,
	// which its tokens are counted to beside the task. Empty for the task's own call
	For string
}

// What a call came back with
type Answer struct {
	Text string
	// Why the model stopped, such as length for a reply cut off at its output cap
	Finish string
	// Route that answered
	Route provider.Route
	// Route that failed before another answered, and why. No model when none did
	Failed  provider.Route
	Failure string
	// Tokens the call that answered took, none when the route said nothing of them
	Usage provider.Usage
}

// Messages of a call made of a system prompt, a prompt and the images or videos it is about
func Prompt(system, prompt string, media ...*sessionsv1.Media) []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	if system != "" {
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: system})
	}
	return append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: prompt, Media: media})
}

// Route a call can take
type candidate struct {
	route provider.Route
}

// Key of what calls learn of the route: its provider of the profile by its id
func (c candidate) key() string {
	return c.route.Provider
}

func (c candidate) same(other candidate) bool {
	return c.key() == other.key() && c.route.Model == other.route.Model
}

// Text the task's model answers the request with. A call that fails is retried where that can help, then falls back along the task's routes,
// and the first failure is the one given when every route fails
func (c *Client) Complete(ctx context.Context, request Request) (string, error) {
	answer, err := c.Ask(ctx, request)
	return answer.Text, err
}

// Answer of the task's model to the request, with the route that gave it and the one that failed before it. A call is retried and falls
// back as Complete's does. One pinned to the main model or to an entry runs there alone
func (c *Client) Ask(ctx context.Context, request Request) (Answer, error) {
	if request.Format != nil {
		if err := schema.Check(request.Format.Schema); err != nil {
			return Answer{}, fmt.Errorf("The schema the answer is to follow can't be read: %s.", strings.TrimSuffix(err.Error(), "."))
		}
	}
	// Every attempt of the call, on every route, is one request to the auxiliary hooks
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
		// A refusal for want of credit is kept with the account's status, which the next route of the provider skips the account by
		if why == reasonRateLimit || why == reasonConnection || why == reasonInvalid {
			c.learned().mark(c.Config.Profile()+"/"+next.key(), why, quarantineTTL)
		}
	}
	return Answer{}, err
}

// What the calls of every task learned, kept by the host
func (c *Client) learned() *learning {
	return c.Tasks.learned()
}

// The one resolver of where work runs, on the providers of the client's profile
func (c *Client) resolver() target.Resolver {
	return target.Resolver{Providers: c.Providers, Credentials: c.Credentials, Models: c.Tasks.catalog()}
}

// Reading of the account of a call about to go out: the session's account on a provider it is on, otherwise the provider's choice
func (c *Client) read(ctx context.Context) target.Read {
	if c.Seat != nil {
		return c.resolver().Seated(ctx, c.Seat)
	}
	return c.resolver().Request(ctx)
}

// Route a pinned request runs on: the session's main model, or the entry it names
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
		return provider.Route{}, errors.New("The session has no main model to run the task on.")
	}
	return main.route, nil
}

// Route a call of the task goes to first
func (c *Client) Route(ctx context.Context, name string) (provider.Route, error) {
	task := c.task(name)
	routes, err := c.routes(ctx, task, c.settings(task), "")
	if err != nil {
		return provider.Route{}, err
	}
	return routes[0].route, nil
}

// Helper returns the model that the provider with the id runs side jobs on when a task leaves its model empty: the cheapest model its
// listing prices that calls tools, otherwise the session's main model on the session's provider, otherwise the provider's default model.
// It is empty when the profile has no such provider or nothing is known about its models.
func (c *Client) Helper(id string) string {
	instance, ok := c.Providers.Instance(c.Config, id)
	if !ok {
		return ""
	}
	return c.helper(context.Background(), instance, c.viewed(instance), false)
}

// viewed returns the provider's route for the session's account, with nothing renewed. On the session's provider the route has
// the session's main model, so a provider with no helper model runs side jobs on that model.
func (c *Client) viewed(instance provider.Instance) provider.Route {
	viewed, _ := c.Credentials.View(instance, "", c.Seat.AccountOn(instance.ID), nil)
	route := viewed.Route
	if c.Main.Provider == instance.ID && c.Main.Model != "" {
		route.Model = c.Main.Model
	}
	return route
}

// Entries of the task's own fallback chain, each "<provider id>:<model>", in the order they are tried
func (c *Client) Chain(name string) []string {
	return c.settings(c.task(name)).chain
}

// Whether a call of the task has a model to go to
func (c *Client) Resolves(ctx context.Context, name string) bool {
	task := c.task(name)
	_, err := c.routes(ctx, task, c.settings(task), "")
	return err == nil
}

// Route a call of the task pinned to the entry, "<provider id>:<model>" of the profile, runs on, as a Request's Entry pins it, read as it
// is kept with nothing renewed. An error a user reads when the profile has no such provider, the entry names no model or the provider
// can't take the call
func (c *Client) Pinned(name, entry string) (provider.Route, error) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, fmt.Errorf("%s does not match a provider and model in the profile %s. Write it as <provider id>:<model>.",
			entry, c.Config.Profile())
	}
	_, route, err := c.resolver().At(c.Config, target.Target{Provider: id, Model: model}, c.resolver().Viewed(c.Seat))
	return route, err
}

func (c *Client) task(name string) Task {
	if task, ok := c.Tasks.TaskOf(c.Config, name); ok {
		return task
	}
	return Task{Name: name}
}

func (c *Client) down(next candidate) bool {
	_, _, out := c.learned().out(c.Config.Profile() + "/" + next.key())
	return out
}

// Routes of the task in the order they are tried, the first the one its settings name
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
	// A vision provider that can't be reached gives way to those that can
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

// Whether the main model may see images: yes unless it is known not to
func (c *Client) mayAnswer(ctx context.Context, route provider.Route) bool {
	sees, known := c.Sees(ctx, route)
	return sees || !known
}

// main returns the session's main model, replaced by the task's model when the task sets a model that the main provider serves. A vision
// task without a model uses the main provider's image model: the main model when it sees images, otherwise the listed model that sees
// images. When Free models only is on, a non-local model not priced at zero is rejected so automatic helpers and fallbacks never bill.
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

// freeRoute reports whether route satisfies Free models only (or the setting is off).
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

// serves reports whether the route's provider serves the model: its listing has the model, or its listing is unreadable and the provider's
// reply decides.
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

// Routes a failed call goes on to: the task's fallback chain, then for a route icebath picked the session's fallback models and, while the
// user chose no provider, any provider of the profile that can take it. For a route the task names, the session's main model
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

// Providers of the profile a task can fall back to when the user chose no provider: local servers first, then the first configured
// ready provider with a model for side jobs.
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

// Route of a fallback chain entry, "<provider id>:<model>"
func (c *Client) entry(ctx context.Context, entry string, vision bool) (provider.Route, bool) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, false
	}
	route, err := c.named(ctx, id, model, vision, false)
	return route, err == nil
}

// named returns the route to the profile's provider with the id. With no model, it takes the provider's helper model, then the session's
// main model when mainModel allows it.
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
	// Model guards judge a helper model as they judge any model the settings pick, nobody there to ask
	if err := c.Tasks.catalog().Unattended(ctx, c.Config, route, ""); err != nil {
		return route, err
	}
	return route, nil
}

// helper returns the model that a provider runs side jobs on when the task's model is empty, on its account's route. For an image job it is
// the listed model that sees images. Otherwise it is the cheapest listed model that calls tools and accepts a long enough context, then
// the route's own model.
func (c *Client) helper(ctx context.Context, instance provider.Instance, route provider.Route, vision bool) string {
	catalog := c.Tasks.catalog()
	if catalog == nil {
		return route.Model
	}
	route.Spec = instance.Spec.Name
	if vision {
		seeing := route
		// Held to free models, the route's own model gives way to the cheapest that sees images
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

// Error of a provider the task names that can't take the call, the provider named as a user knows it
func missing(name string, spec provider.Spec) error {
	if spec.Auth == provider.AuthOAuth {
		return fmt.Errorf("%s is set for this helper job, but it has no account that can be used. Sign in in /providers, or pick another "+
			"model for the job under Helper models in /settings.", name)
	}
	return fmt.Errorf("%s is set for this helper job, but it has no account that can be used. Add an account in /providers, or pick another "+
		"model for the job under Helper models in /settings.", name)
}

// Refusal of a helper job no provider can do
type NoProvider struct {
	// Title of the job
	Job string
}

func (e *NoProvider) Error() string {
	job := "this helper job"
	if e.Job != "" {
		job = "the helper job " + e.Job
	}
	return "No provider can do " + job + ". Connect a provider in /providers, or pick a model for the job under Helper models in /settings."
}
