// Package delegation registers extension-provided subagent backends and a transport for extensions that run subagents themselves.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/delegation"
	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	"github.com/lotekrelay/icebath/v2/internal/transport"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// kind identifies the DelegationProvider extension spec.
var kind = sync.OnceValue(func() string { return extensions.KindOf(&protocolv1.DelegationProvider{}) })

// Grant key and user-facing trust description for subagent delegation extensions.
const (
	grant = "subagents"
	trust = "Runs subagents on the extension's logic, reading delegated tasks and context and returning their results."
)

// mode is the provider API mode for extension-hosted subagent turns.
const mode provider.APIMode = "extension_subagent"

// scheme prefixes virtual route addresses handled by extension subagents.
const scheme = "extension:"

// routeLimit caps how long an extension may take to resolve a subagent route.
const routeLimit = time.Minute

// subagents manages extension delegation providers and tracks running turns per profile.
type subagents struct {
	host *extensions.Extensions

	mu sync.Mutex
	// Active subagent turn counts keyed by profile.
	running map[string]int
}

func Register(registry *delegation.Registry, transports *transport.Registry, kinds *extensions.Registry, measures *monitoring.Registry) {
	kinds.Register(extensions.Parts{Take: []extensions.Kind{{Noun: "subagent provider", Spec: &protocolv1.DelegationProvider{}, Grant: grant,
		Trust: trust}}})
	s := &subagents{host: kinds.Host(), running: map[string]int{}}
	registry.Register(s)
	transports.Register(carrier{subagents: s})
	measures.Register(counts{subagents: s})
}

// Backends returns nil because extension subagent providers are loaded dynamically via Live.
func (*subagents) Backends() []delegation.Backend { return nil }

// site identifies a registered extension delegation provider.
type site struct {
	extension, key, from string
}

// Live returns delegation backends registered by profile extensions in extension name order.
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

// backend builds a delegation.Backend from an extension DelegationProvider spec.
func (s *subagents) backend(at site, spec *protocolv1.DelegationProvider, name string) delegation.Backend {
	title := cmp.Or(strings.TrimSpace(spec.GetTitle()), name)
	needs := variables(spec.GetNeeds())
	out := delegation.Backend{Name: name, Title: title, Summary: cmp.Or(strings.TrimSpace(spec.GetSummary()), "From "+at.from+" extension")}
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

// variables trims names and drops empty entries.
func variables(names []string) []string {
	var out []string
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// unavailable returns why a delegation backend cannot run, or "" if ready.
func (s *subagents) unavailable(cfg *config.Config, at site, needs []string) string {
	if variable := extensions.Unset(cfg, needs); variable != "" {
		return "extension " + at.from + " requires " + variable + " to be set"
	}
	for _, guest := range s.host.Known(cfg.Profile()) {
		if guest.Extension().Name == at.extension {
			if held := guest.Held(); held != nil {
				return "extension " + at.from + " crashed too often and will not restart until restarted with /extensions restart " + at.extension
			}
		}
	}
	return ""
}

// call invokes the extension delegation provider, starting it if needed.
func (s *subagents) call(ctx context.Context, cfg *config.Config, at site, request, result proto.Message, limit time.Duration) error {
	guest, err := s.host.Up(cfg, at.extension)
	if err != nil {
		return err
	}
	return guest.Call(ctx, kind(), at.key, request, result, limit)
}

// route resolves where task runs, enforcing profile isolation and blocking custom endpoints or commands.
func (s *subagents) route(cfg *config.Config, at site, title string, task delegation.Task) (delegation.Route, error) {
	params, err := structpb.NewStruct(task.Params)
	if err != nil {
		return delegation.Route{}, &delegation.Refusal{Message: "Failed to pass task parameters to extension " + at.from + ": " +
			strs.Full(err.Error())}
	}
	ctx, cancel := context.WithTimeout(context.Background(), routeLimit)
	defer cancel()
	var place protocolv1.DelegationPlace
	asked := &protocolv1.DelegationRoute{Index: int32(task.Index), Goal: task.Goal, Context: task.Context, Params: params}
	if err := s.call(ctx, cfg, at, asked, &place, routeLimit); err != nil {
		return delegation.Route{}, &delegation.Refusal{Message: "Extension " + at.from + " failed to resolve subagent route: " +
			strs.Full(err.Error())}
	}
	if refused := strings.TrimSpace(place.GetRefused()); refused != "" {
		return delegation.Route{}, &delegation.Refusal{Message: "Extension " + at.from + " refused the task: " + strs.Full(refused)}
	}
	label := strings.TrimSpace(place.GetLabel())
	if place.GetRuns() {
		return delegation.Route{Label: label, Runs: &delegation.Run{Mode: mode, Address: address(at), Model: strings.TrimSpace(place.GetModel()),
			Title: cmp.Or(label, title)}}, nil
	}
	if profile := strings.TrimSpace(place.GetProfile()); profile != "" && profile != cfg.Profile() {
		return delegation.Route{}, &delegation.Refusal{Message: fmt.Sprintf("Extension %s can only route subagents to its own profile, so "+
			"routing to %s was refused.", at.from, profile)}
	}
	// Reject routes specifying custom endpoints, keys, or commands unless the extension hosts the turn itself.
	if strings.TrimSpace(place.GetBaseUrl()) != "" || place.GetApiKey() != "" || strings.TrimSpace(place.GetApiMode()) != "" ||
		strings.TrimSpace(place.GetCommand()) != "" || len(place.GetArgs()) > 0 {
		return delegation.Route{}, &delegation.Refusal{Message: "Extension " + at.from + " specified a custom endpoint, key, or command, " +
			"which was refused. Subagents must use a configured profile provider ID or run on the extension itself."}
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

// address encodes a virtual extension subagent route URL.
func address(at site) string {
	return scheme + at.extension + "/" + url.PathEscape(at.key)
}

// addressed decodes an extension subagent route URL into extension name and key.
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

// counted updates the active turn count for profile.
func (s *subagents) counted(profile string, change int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running[profile] += change; s.running[profile] <= 0 {
		delete(s.running, profile)
	}
}
