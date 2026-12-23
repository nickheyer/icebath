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

	auxiliaryconfig "github.com/lotekrelay/icebath/v2/internal/auxiliary/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	"github.com/lotekrelay/icebath/v2/internal/models"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/provider/target"
	"github.com/lotekrelay/icebath/v2/internal/tools/schema"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// quarantineTTL is how long failed routes are skipped after a temporary failure.
const quarantineTTL = time.Minute

// Client invokes helper tasks for a session or standalone job, tracking the session's main model.
type Client struct {
	Tasks       *Registry
	Config      *config.Config
	Providers   *provider.Registry
	Transports  *transport.Registry
	Credentials *credentials.Registry
	// Main is the session main model route, with an empty Model when no usable model is configured.
	Main provider.Route
	// Chosen reports whether the user selected the main provider rather than auto-selecting the first connected one.
	Chosen bool
	// ImageInput controls how images reach the main model: auto, native, or text.
	ImageInput string
	// Fallbacks lists the main model fallback chain tried after a task's own fallback chain.
	Fallbacks []target.Target
	// Seat stores the session's credential accounts so helper calls on the same provider share them, or is nil outside a session.
	Seat *credentials.Seat
	// Scope is the prompt-cache scope shared with session requests, or empty outside a session.
	Scope string
	// Used receives token usage for each completed call along with the task name and answering route.
	Used func(task string, route provider.Route, usage provider.Usage)
	// Waiting receives status text while a call sleeps before retrying, then "" when it resumes.
	Waiting func(line string)
	// DataUse is the baseline list of data-use restrictions (for example, no_training) applied to all session calls.
	DataUse []string
	// gained stores additional data-use restrictions accumulated during the session after Client creation.
	gained struct {
		mu   sync.Mutex
		uses []string
	}
}

// Read appends data-use restrictions from content processed during the session.
func (c *Client) Read(uses []string) {
	if c == nil || len(uses) == 0 {
		return
	}
	c.gained.mu.Lock()
	defer c.gained.mu.Unlock()
	c.gained.uses = dataUse(nil, c.gained.uses, uses)
}

// taken returns the data-use restrictions added via Read.
func (c *Client) taken() []string {
	c.gained.mu.Lock()
	defer c.gained.mu.Unlock()
	return slices.Clone(c.gained.uses)
}

// Request describes a single auxiliary task call.
type Request struct {
	Task     string
	Messages []*sessionsv1.Message
	// Model overrides the task's configured model.
	Model     string
	MaxTokens int
	// Temperature is the sampling temperature, omitted if the target route rejects temperature.
	Temperature *float64
	// Format requests a single JSON value matching the schema. Routes without native structured output receive
	// schema instructions in the prompt, and non-conforming answers are retried once.
	Format *provider.Format
	// Tools lists function definitions in provider.Request format. Routes without tool support refuse calls with tools.
	Tools []map[string]any
	// Timeout overrides the task response timeout.
	Timeout time.Duration
	// Extra merges additional request fields over the task's configured extra fields.
	Extra map[string]any
	// Reasoning overrides the task's reasoning effort (for example, "none" to disable thinking).
	Reasoning *string
	// Main forces the call onto the session's main model, ignoring task settings.
	Main bool
	// Entry forces the call onto a specific "<provider id>:<model>" pair, ignoring task settings.
	Entry string
	// Progress is called on each streamed output chunk and prompt-read progress update.
	Progress func()
	// Reading is called with durations spent reading the prompt before output begins.
	Reading func(spent time.Duration)
	// For identifies the caller sharing a common task (for example, an extension name) for usage attribution.
	For string
	// Raw skips schema validation and returns text without falling back to reasoning.
	Raw bool
	// DataUse adds per-request data-use restrictions on top of message and session restrictions.
	DataUse []string
	// route pins the call to a pre-resolved route without fallback (used by one-shot calls).
	route *provider.Route
}

// Answer is the result of a completed auxiliary call.
type Answer struct {
	Text string
	// Reasoning contains the model's reasoning output, if any.
	Reasoning string
	// Calls lists any tool calls returned by the model.
	Calls []*sessionsv1.ToolCall
	// Finish is the provider stop reason (for example, "length").
	Finish string
	// Model is the serving model ID reported by the provider, if any.
	Model string
	// Route is the route that answered the call.
	Route provider.Route
	// Failed and Failure record the primary route and error if a fallback route answered instead.
	Failed  provider.Route
	Failure string
	// Usage stores token usage for the answering call.
	Usage provider.Usage
}

// Prompt builds a user message (with optional system prompt and media) for a helper call.
func Prompt(system, prompt string, media ...*sessionsv1.Media) []*sessionsv1.Message {
	var messages []*sessionsv1.Message
	if system != "" {
		messages = append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_SYSTEM, Text: system})
	}
	return append(messages, &sessionsv1.Message{Role: sessionsv1.Role_ROLE_USER, Text: prompt, Media: media})
}

// candidate pairs a route with any pre-flight Unavailable error.
type candidate struct {
	route   provider.Route
	refused *Unavailable
}

// Complete runs a helper task with retries and fallback, returning the response text or the primary route error.
func (c *Client) Complete(ctx context.Context, request Request) (string, error) {
	answer, err := c.Ask(ctx, request)
	return answer.Text, err
}

// Ask runs a helper task with retries and fallback, returning the full Answer or the primary route error.
func (c *Client) Ask(ctx context.Context, request Request) (Answer, error) {
	if request.Format != nil {
		if err := schema.Check(request.Format.Schema); err != nil {
			return Answer{}, fmt.Errorf("The answer schema is invalid: %s.", strings.TrimSuffix(err.Error(), "."))
		}
	}
	// Share one call record across all attempts and forward prompt-reading updates to the caller.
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
		// Account status tracks credit/auth failures, while temporary failures quarantine the affected backend scope.
		if passing(why) {
			c.learned().mark(c.Config.Profile(), struck, quarantineTTL)
		}
	}
	return Answer{}, err
}

// onward returns fallback routes to try after err, or false if fallback cannot succeed.
// Auth failures on explicitly configured routes only fall back along the task's fallback chain.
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

// skips reports whether next matches a failed deployment, an affected backend scope, or an active quarantine.
func (c *Client) skips(next candidate, failed []outage) bool {
	identity, _ := c.identity(next.route)
	return slices.ContainsFunc(failed, func(o outage) bool {
		return provider.SameDeployment(identity, o.identity) || o.covers(identity)
	}) || c.down(next)
}

// learned returns the shared route outage tracker.
func (c *Client) learned() *learning {
	return c.Tasks.learned()
}

// resolver returns a target.Resolver configured for this client.
func (c *Client) resolver() target.Resolver {
	return target.Resolver{Providers: c.Providers, Credentials: c.Credentials, Models: c.Tasks.catalog()}
}

// read returns the credential reader for outgoing calls (session-seated when in a session).
func (c *Client) read(ctx context.Context) target.Read {
	if c.Seat != nil {
		return c.resolver().Seated(ctx, c.Seat)
	}
	return c.resolver().Request(ctx)
}

// pinned resolves a route pinned to request.Entry or the session's main model.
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

// Route returns the first usable route for task name, or the pre-flight error if none is available.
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

// Helper returns the default auxiliary model ID for provider id, or "" if unavailable.
func (c *Client) Helper(ctx context.Context, id string) string {
	instance, ok := c.Providers.Instance(c.Config, id)
	if !ok {
		return ""
	}
	return c.helper(ctx, instance, c.viewed(instance), false)
}

// viewed returns a non-refreshing route view for instance, defaulting Model to the session's main model on the same provider.
func (c *Client) viewed(instance provider.Instance) provider.Route {
	viewed, _ := c.Credentials.View(instance, "", c.Seat.AccountOn(instance.ID), nil)
	route := viewed.Route
	if c.Main.Provider == instance.ID && c.Main.Model != "" {
		route.Model = c.Main.Model
	}
	return route
}

// Chain returns the configured fallback chain entries ("<provider id>:<model>") for task name.
func (c *Client) Chain(name string) []string {
	return c.settings(c.task(name)).chain
}

// Resolves reports whether task name resolves to a usable route.
func (c *Client) Resolves(ctx context.Context, name string) bool {
	_, err := c.Route(ctx, name)
	return err == nil
}

// Pinned resolves an explicit "<provider id>:<model>" entry without refreshing credentials.
func (c *Client) Pinned(name, entry string) (provider.Route, error) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, fmt.Errorf("%s does not match a provider and model in profile %s. Use <provider id>:<model>.",
			entry, c.Config.Profile())
	}
	_, route, err := c.resolver().At(c.Config, target.Target{Provider: id, Model: model}, c.resolver().Viewed(c.Seat))
	return route, err
}

// task looks up task name in the registry, returning a bare Task if unregistered.
func (c *Client) task(name string) Task {
	if task, ok := c.Tasks.TaskOf(c.Config, name); ok {
		return task
	}
	return Task{Name: name}
}

// down reports whether next is currently quarantined from a recent failure.
func (c *Client) down(next candidate) bool {
	identity, _ := c.identity(next.route)
	reason, left, out := c.learned().out(c.Config.Profile(), identity)
	if out {
		log.Debug().Str("provider", next.route.Provider).Str("model", next.route.Model).Str("reason", reason).Dur("left", left).
			Msg("Skipping quarantined helper route")
	}
	return out
}

// routes resolves the ordered list of candidate routes for task.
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
	// Fall back to another vision-capable provider if the configured vision provider is unreachable.
	if task.Vision {
		routes := c.auto(ctx, task, s.model)
		if len(routes) == 0 {
			routes = c.fallbacks(ctx, task, s, false, s.model)
		}
		if len(routes) > 0 {
			return routes, nil
		}
	}
	// Emit pre-flight unavailability as a failing candidate so normal fallback logic runs.
	if unavailable, ok := errors.AsType[*Unavailable](err); ok {
		unavailable.Job = cmp.Or(task.Title, task.Name)
		return []candidate{{route: route, refused: unavailable}}, nil
	}
	if routes := c.chained(ctx, task, s); len(routes) > 0 {
		return routes, nil
	}
	return nil, err
}

// chained resolves valid routes from the task's fallback chain.
func (c *Client) chained(ctx context.Context, task Task, s settings) []candidate {
	var routes []candidate
	for _, entry := range s.chain {
		if route, err := c.entry(ctx, entry, task.Vision); err == nil {
			routes = append(routes, candidate{route: route})
		}
	}
	return routes
}

// auto returns automatic candidate routes: the main model first, followed by vision-capable profile providers for vision tasks.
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

// mayAnswer reports whether route supports images (or its image capability is unknown).
func (c *Client) mayAnswer(ctx context.Context, route provider.Route) bool {
	sees, known := c.Sees(ctx, route)
	return sees || !known
}

// main returns the session's main route (or a compatible task or vision model), enforcing FreeOnly when enabled.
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

// freeRoute reports whether route satisfies the FreeOnly constraint.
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

// serves reports whether route's provider listing includes model (or true if no listing is available).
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

// fallbacks returns fallback candidates after the primary route fails.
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

// discover finds available fallback providers when no provider was explicitly chosen: local servers first, then the first ready keyed provider.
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

// entry resolves a "<provider id>:<model>" fallback chain item.
func (c *Client) entry(ctx context.Context, entry string, vision bool) (provider.Route, error) {
	id, model := c.resolver().Split(c.Config, entry)
	if id == "" || model == "" {
		return provider.Route{}, fmt.Errorf("%s does not match a provider and model in profile %s. Use <provider id>:<model>.",
			entry, c.Config.Profile())
	}
	return c.named(ctx, id, model, vision, false)
}

// named resolves a route for provider id and model, falling back to the provider's helper or main model.
func (c *Client) named(ctx context.Context, id, model string, vision, mainModel bool) (provider.Route, error) {
	instance, ok := c.Providers.Instance(c.Config, id)
	if !ok {
		return provider.Route{}, fmt.Errorf("Profile %s has no provider %s. Add it in /providers, or pick another under Helper models in /settings.",
			c.Config.Profile(), id)
	}
	if model == "" {
		model = c.helper(ctx, instance, c.viewed(instance), vision)
	}
	if model == "" && mainModel && c.Main.Provider == instance.ID {
		model = c.Main.Model
	}
	if model == "" {
		return provider.Route{}, fmt.Errorf("No model is configured for %s. Pick a model under Helper models in /settings.",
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
	// Enforce unattended model guards on helper models.
	if err := c.Tasks.catalog().Unattended(ctx, c.Config, route, ""); err != nil {
		return route, err
	}
	return route, nil
}

// helper selects the default helper or vision model for instance when no task model is configured.
func (c *Client) helper(ctx context.Context, instance provider.Instance, route provider.Route, vision bool) string {
	catalog := c.Tasks.catalog()
	if catalog == nil {
		return route.Model
	}
	route.Spec = instance.Spec.Name
	if vision {
		seeing := route
		// With FreeOnly enabled, avoid non-local paid main models and pick the cheapest vision model.
		if !instance.Spec.Local && c.Config.GetBool(auxiliaryconfig.FreeOnly) {
			seeing.Model = ""
		}
		if model, named := catalog.VisionModel(ctx, c.Config, seeing); named {
			return model
		}
	}
	return catalog.HelperModel(ctx, c.Config, route, "")
}

// free returns an error if FreeOnly is enabled and route is a non-local paid model.
func (c *Client) free(ctx context.Context, instance provider.Instance, route provider.Route) error {
	if instance.Spec.Local || !c.Config.GetBool(auxiliaryconfig.FreeOnly) {
		return nil
	}
	if catalog := c.Tasks.catalog(); catalog != nil && models.Free(catalog.Facts(ctx, c.Config, route).Price) {
		return nil
	}
	return fmt.Errorf("Free models only is enabled, but %s does not list %s as free, so it was skipped. Pick a free model under Helper models in "+
		"/settings, or turn off Free models only.", instance.Label(), route.Model)
}

// Unavailable indicates a configured provider cannot currently accept the call.
type Unavailable struct {
	// Job is the job title and Provider is the profile provider ID.
	Job, Provider string
	// Cause explains why the provider is unready.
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

// Reason returns a single-line summary of why the provider is unavailable.
func (e *Unavailable) Reason() string {
	if e.Cause == nil {
		return e.Provider + " can't take the call now"
	}
	return cmp.Or(e.Cause.Short, strs.Line(e.Cause.Text), e.Provider+" can't take the call now")
}

// stop returns the underlying Stop reason, defaulting to StopUnset.
func (e *Unavailable) stop() credentials.Stop {
	if e.Cause == nil {
		return credentials.StopUnset
	}
	return e.Cause.Stop
}

// NoProvider indicates that no configured provider can serve the helper task.
type NoProvider struct {
	// Job is the job title.
	Job string
	// Profile is the non-default profile name, if applicable.
	Profile string
	// Settings stores any config parse/load error.
	Settings error
	// bare reports whether the profile has zero configured providers.
	bare bool
}

// none builds a NoProvider error for task.
func (c *Client) none(task Task) *NoProvider {
	refusal := &NoProvider{Job: cmp.Or(task.Title, task.Name), Settings: misread(c.Config)}
	if name := c.Config.Profile(); name != "" && name != profile.Default {
		refusal.Profile, refusal.bare = name, len(c.Providers.Every(c.Config)) == 0
	}
	return refusal
}

// misread returns any profile or shared config parse/load error.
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
	text := "No provider can run " + job + ". Connect a provider in /providers, or pick a model under Helper models in /settings."
	switch {
	case e.Profile != "" && e.bare && e.Settings == nil:
		text = "No provider can run " + job + ". Profile " + e.Profile + " has no providers yet. Add a provider in /providers on this profile, " +
			"or pick a model under Helper models in /settings."
	case e.Profile != "":
		text = "No provider in profile " + e.Profile + " can run " + job + ". Connect a provider in /providers on this profile, or pick " +
			"a model under Helper models in /settings."
	}
	if e.Settings != nil {
		text += " " + strs.Full(e.Settings.Error())
	}
	return text
}

func (e *NoProvider) Unwrap() error { return e.Settings }
