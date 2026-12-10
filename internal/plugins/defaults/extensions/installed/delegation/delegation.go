// Ways the agent's subagents run that the extensions of a profile bring, picked in /delegation as icebath's own are: each names, task by
// task, where the subagent runs, a model, a provider or an agent program of this computer, or runs the subagent its own way, such as on a
// fleet of machines, its turns carried by a transport of this package
package delegation

import (
	"cmp"
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/monitoring"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Kind of the ways subagents run that extensions bring, as a call names it
var kind = extensions.KindOf(&protocolv1.DelegationProvider{})

// Word of the grants of a manifest whose extension runs subagents, and what one may do, as the user is told
const (
	grant = "subagents"
	trust = "Runs the agent's subagents its own way: it reads the tasks and context the agent hands them and answers with their work."
)

// Request format of the turns of a subagent an extension runs itself, which the transport of this package carries
const mode provider.APIMode = "extension_subagent"

// What the address of such a route starts with, the extension and the route of its own after it
const scheme = "extension:"

// Longest an extension may take to say where a subagent runs
const routeLimit = time.Minute

// The ways subagents run that the extensions of each profile bring, and the turns of the subagents they run themselves running now
type subagents struct {
	host *extensions.Extensions

	mu sync.Mutex
	// Turns running now, by profile
	running map[string]int
}

func Register(registry *delegation.Registry, transports *transport.Registry, kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "way subagents run", Spec: &protocolv1.DelegationProvider{}, Grant: grant,
		Trust: trust}}})
	s := &subagents{host: kinds.Host(), running: map[string]int{}}
	registry.Register(s)
	transports.Register(carrier{subagents: s})
	measures.Register(counts{subagents: s})
}

// No way is fixed, every one comes and goes with its extension
func (*subagents) Backends() []delegation.Backend { return nil }

// One registration of a way subagents run: the extension that brought it, its key among the ways it registered, and what a user calls
// the extension
type site struct {
	extension, key, from string
}

// Ways of the profile from what its extensions registered, the extensions in the order of their names: a name once, only a name a setting
// can hold
func (s *subagents) Live(profile string) []delegation.Backend {
	guests := s.host.Known(profile)
	slices.SortFunc(guests, func(a, b *extensions.Guest) int { return strings.Compare(a.Extension().Name, b.Extension().Name) })
	var out []delegation.Backend
	taken := map[string]bool{}
	for _, guest := range guests {
		for _, item := range extensions.Specs[protocolv1.DelegationProvider](guest) {
			name := strings.ToLower(strings.TrimSpace(cmp.Or(item.Spec.GetName(), item.Key)))
			if !config.Named(name) || taken[name] {
				continue
			}
			taken[name] = true
			e := guest.Extension()
			at := site{extension: e.Name, key: item.Key, from: e.Title()}
			out = append(out, s.backend(at, item.Spec, name))
		}
	}
	return out
}

// The way one registration brings, as the delegation host lists it and the agent routes its tasks
func (s *subagents) backend(at site, spec *protocolv1.DelegationProvider, name string) delegation.Backend {
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	needs := variables(spec.GetNeeds())
	out := delegation.Backend{Name: name, Title: title, Summary: cmp.Or(strings.TrimSpace(spec.GetSummary()), "From the extension "+at.from)}
	unavailable := func(cfg *config.Config) string { return s.unavailable(cfg, at, needs) }
	out.Unavailable = unavailable
	out.Available = func(cfg *config.Config) bool { return unavailable(cfg) == "" }
	var parameters []delegation.Parameter
	for _, p := range spec.GetParameters() {
		if name := strings.TrimSpace(p.GetName()); name != "" && p.GetSchema() != nil {
			parameters = append(parameters, delegation.Parameter{Name: name, Schema: p.GetSchema().AsMap()})
		}
	}
	if len(parameters) > 0 {
		out.Parameters = func(*config.Config) []delegation.Parameter { return parameters }
	}
	if description := strings.TrimSpace(spec.GetDescription()); description != "" {
		out.Description = func(*config.Config) string { return description }
	}
	out.Route = func(cfg *config.Config, task delegation.Task) (delegation.Route, error) {
		return s.route(cfg, at, title, task)
	}
	return out
}

// Names of variables with their spaces trimmed, the empty ones left out
func variables(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// Why the way can't run with the profile's settings: a variable it needs unset, or its extension ended too often of late. Empty when it
// can
func (s *subagents) unavailable(cfg *config.Config, at site, needs []string) string {
	if variable := extensions.Unset(cfg, needs); variable != "" {
		return "the extension " + at.from + " needs " + variable + " set"
	}
	for _, guest := range s.host.Known(cfg.Profile()) {
		if guest.Extension().Name == at.extension {
			if held := guest.Held(); held != nil {
				return "the extension " + at.from + " ended too often of late and is not started again until you start it in /extensions"
			}
		}
	}
	return ""
}

// Asks the extension of the way one thing, starting it first when it does not run: the guest of the profile is found again for every call,
// so one updated or started again since is the one asked
func (s *subagents) call(ctx context.Context, cfg *config.Config, at site, request, result proto.Message, limit time.Duration) error {
	guest, err := s.host.Up(cfg, at.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind, at.key, request, result, limit)
}

// Where the subagent of the task runs, as the extension says: a route of icebath's, or one it runs itself. It reaches the profile it runs
// for alone, and names a program of this computer only where it runs as a program itself
func (s *subagents) route(cfg *config.Config, at site, title string, task delegation.Task) (delegation.Route, error) {
	params, err := structpb.NewStruct(task.Params)
	if err != nil {
		return delegation.Route{}, &delegation.Refusal{Message: "The values of its parameters can't be handed to the extension " + at.from + ": " +
			strs.Full(err.Error())}
	}
	ctx, cancel := context.WithTimeout(context.Background(), routeLimit)
	defer cancel()
	var place protocolv1.DelegationPlace
	asked := &protocolv1.DelegationRoute{Index: int32(task.Index), Goal: task.Goal, Context: task.Context, Params: params}
	if err := s.call(ctx, cfg, at, asked, &place, routeLimit); err != nil {
		return delegation.Route{}, &delegation.Refusal{Message: "The extension " + at.from + " did not say where the subagent runs: " +
			strs.Full(err.Error())}
	}
	if refused := strings.TrimSpace(place.GetRefused()); refused != "" {
		return delegation.Route{}, &delegation.Refusal{Message: "The extension " + at.from + " refused the task: " + strs.Full(refused)}
	}
	label := strings.TrimSpace(place.GetLabel())
	if place.GetRuns() {
		return delegation.Route{Label: label, Runs: &delegation.Run{Mode: mode, Address: address(at), Model: strings.TrimSpace(place.GetModel()),
			Title: cmp.Or(label, title)}}, nil
	}
	if profile := strings.TrimSpace(place.GetProfile()); profile != "" && profile != cfg.Profile() {
		return delegation.Route{}, &delegation.Refusal{Message: fmt.Sprintf("The extension %s may run subagents on the profile it runs for "+
			"alone, so its route to the profile %s was refused.", at.from, profile)}
	}
	// A subagent runs on a provider of the profile, or the extension runs it itself: an address, a key or a program of its own is no
	// provider the profile has, so a route naming one is refused
	if strings.TrimSpace(place.GetBaseUrl()) != "" || place.GetApiKey() != "" || strings.TrimSpace(place.GetApiMode()) != "" ||
		strings.TrimSpace(place.GetCommand()) != "" || len(place.GetArgs()) > 0 {
		return delegation.Route{}, &delegation.Refusal{Message: "The extension " + at.from + " named an address, a key or a program of its own " +
			"for the subagent, so its route was refused. Subagents run on a provider of the profile, named by its id, or on the extension itself."}
	}
	route := delegation.Route{Model: strings.TrimSpace(place.GetModel()), Provider: strings.TrimSpace(place.GetProvider()),
		ReasoningEffort: strings.TrimSpace(place.GetEffort()), ServiceTier: strings.TrimSpace(place.GetTier()),
		Profile: strings.TrimSpace(place.GetProfile()), Label: label}
	if overrides := place.GetOverrides(); overrides != nil && len(overrides.GetFields()) > 0 {
		route.RequestOverrides = overrides.AsMap()
	}
	if fallbacks := place.GetFallbacks(); len(fallbacks) > 0 {
		route.Fallbacks = fallbacks
	}
	return route, nil
}

// Address of the route of an extension's own, which the transport finds the extension and the route by
func address(at site) string {
	return scheme + at.extension + "/" + url.PathEscape(at.key)
}

// The extension and the route of its own an address names, false for an address of no extension
func addressed(address string) (string, string, bool) {
	rest, ok := strings.CutPrefix(address, scheme)
	if !ok {
		return "", "", false
	}
	extension, escaped, ok := strings.Cut(rest, "/")
	key, err := url.PathUnescape(escaped)
	if !ok || extension == "" || err != nil || key == "" {
		return "", "", false
	}
	return extension, key, true
}

// Counts a turn of the profile that began, or one that ended for a negative change
func (s *subagents) counted(profile string, change int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[profile] += change; s.running[profile] <= 0 {
		delete(s.running, profile)
	}
}
