// Package delegation resolves subagent execution backends, model routing, and backend settings.
package delegation

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Default is the backend name selected when delegation.backend is blank or unset.
const Default = "default"

// Task represents one delegated task passed to a backend for routing.
type Task struct {
	// Zero-based task index within the delegate_task call.
	Index   int
	Goal    string
	Context string
	// Backend-declared parameter values provided by the model.
	Params map[string]any
}

// Route specifies how a delegated subagent runs; empty fields inherit from the parent agent.
type Route struct {
	Model string
	// Provider ID in the target profile.
	Provider string
	// Extra request fields merged into each subagent model call.
	RequestOverrides map[string]any
	// Reasoning effort override ("none" disables reasoning).
	ReasoningEffort string
	// Requested service tier; fails the task if unsupported by the target model.
	ServiceTier string
	// Requested speed mode when ServiceTier is empty; defaults to parent session speed if empty.
	Speed string
	// Fallback models as provider:model; nil uses configured Fallbacks, empty slice disables fallbacks.
	Fallbacks []string
	// Profile providing the default model, keys, reasoning, and fallbacks.
	Profile string
	// Display label for the selected route in tool output.
	Label string
	// Custom remote or external execution target, bypassing standard provider/model fields when non-nil.
	Runs *Run
}

// Run describes an external or custom transport target for a backend-managed subagent.
type Run struct {
	Mode    provider.APIMode
	Address string
	Model   string
	Title   string
}

// Route converts r into a provider.Route displaying r.Title instead of the raw address.
func (r Run) Route() provider.Route {
	return provider.Route{Model: r.Model, BaseURL: r.Address, Mode: r.Mode, Auth: provider.AuthNone, Address: provider.Written{As: r.Title, Read: r.Address}}
}

// Instance converts r into a synthetic provider.Instance for status and session display.
func (r Run) Instance() provider.Instance {
	return provider.Instance{Spec: provider.Spec{DisplayName: r.Title, Mode: r.Mode}, Address: provider.Written{As: r.Title, Read: r.Address}, Known: true}
}

// Parameter defines a backend-specific task parameter exposed in delegate_task.
type Parameter struct {
	Name string
	// JSON schema for the parameter value.
	Schema map[string]any
}

// Refusal rejects a single delegated task without failing sibling tasks in the same call.
type Refusal struct {
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Backend defines a subagent routing strategy selected via delegation.backend.
type Backend struct {
	// Selector value for delegation.backend.
	Name  string
	Title string
	// Short description shown in method pickers.
	Summary string
	// Reports whether this backend can run in cfg; nil means always available.
	Available func(cfg *config.Config) bool
	// Explains why the backend cannot run in cfg, or nil for generic unavailability text.
	Unavailable func(cfg *config.Config) string
	// Returns extra task parameters added to delegate_task, or nil when none are needed.
	Parameters func(cfg *config.Config) []Parameter
	// Returns text appended to delegate_task's tool description, or empty when none is needed.
	Description func(cfg *config.Config) string
	// Computes the Route for task, returning *Refusal to reject only that task.
	Route func(cfg *config.Config, task Task) (Route, error)
	// Backend-specific settings registered under delegation.backends.<name>.
	Fields []config.Setting
}

// Settings returns the backend's config map under delegation.backends.<name>, or nil if unset.
func (b Backend) Settings(cfg *config.Config) map[string]any {
	backends, _ := cfg.Get(delegationconfig.Backends).(map[string]any)
	own, _ := backends[b.Name].(map[string]any)
	return own
}

// Reserved lists delegate_task fields that backends cannot declare as custom parameters.
var Reserved = sync.OnceValue(func() map[string]bool {
	return map[string]bool{"goal": true, "context": true, "index": true, "output_schema": true, "images": true, "group": true, "role": true,
		"toolsets": true, "provider": true, "model": true}
})

var parameterName = lazyRegexp(`^[a-z][a-z0-9_]{0,63}$`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// Declared returns valid, non-reserved task parameters declared by b, logging warnings for invalid names.
func (b Backend) Declared(cfg *config.Config) []Parameter {
	if b.Parameters == nil {
		return nil
	}
	var out []Parameter
	pattern := parameterName()
	reserved := Reserved()
	for _, p := range b.Parameters(cfg) {
		if !pattern.MatchString(p.Name) || reserved[p.Name] {
			log.Warn().Str("method", b.Name).Str("parameter", p.Name).Msg("Subagent method declares a reserved or invalid task parameter; ignoring it")
			continue
		}
		if p.Schema == nil {
			continue
		}
		out = append(out, p)
	}
	return out
}

// Addendum returns the trimmed description text added by b to delegate_task.
func (b Backend) Addendum(cfg *config.Config) string {
	if b.Description == nil {
		return ""
	}
	return strings.TrimSpace(b.Description(cfg))
}

func (b Backend) available(cfg *config.Config) bool {
	return b.Available == nil || b.Available(cfg)
}

type Registrant interface {
	Backends() []Backend
}

type Registry struct {
	registrants []Registrant
}

func (r *Registry) Register(registrant Registrant) {
	r.registrants = append(r.registrants, registrant)
}

func (r *Registry) Backends() []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		backends = append(backends, registrant.Backends()...)
	}
	return backends
}

// Live is implemented by registrants providing dynamic per-profile backends.
type Live interface {
	Registrant
	Live(profile string) []Backend
}

// Live returns dynamic backends currently available for profile.
func (r *Registry) Live(profile string) []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			backends = append(backends, live.Live(profile)...)
		}
	}
	return backends
}

// Registry.Of returns static backends followed by dynamic backends for cfg's profile, deduplicated by name.
func (r *Registry) Of(cfg *config.Config) []Backend {
	backends := r.Backends()
	for _, backend := range r.Live(cfg.Profile()) {
		if !slices.ContainsFunc(backends, func(b Backend) bool { return strings.EqualFold(b.Name, backend.Name) }) {
			backends = append(backends, backend)
		}
	}
	return backends
}

// Backend returns the static registered backend matching name, or false if not found.
func (r *Registry) Backend(name string) (Backend, bool) {
	for _, backend := range r.Backends() {
		if strings.EqualFold(backend.Name, name) {
			return backend, true
		}
	}
	return Backend{}, false
}

// BackendOf returns the static or dynamic backend matching name for cfg's profile.
func (r *Registry) BackendOf(cfg *config.Config, name string) (Backend, bool) {
	for _, backend := range r.Of(cfg) {
		if strings.EqualFold(backend.Name, name) {
			return backend, true
		}
	}
	return Backend{}, false
}

// Configured returns the configured delegation.backend name, defaulting to Default.
func Configured(cfg *config.Config) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(delegationconfig.Backend))), Default)
}

// configuredText returns the unexpanded env var reference for delegation.backend when present, otherwise Configured(cfg).
func configuredText(cfg *config.Config) string {
	if written := strings.TrimSpace(cast.ToString(cfg.Written(delegationconfig.Backend))); config.Referencing(written) {
		return written
	}
	return Configured(cfg)
}

// Status returns the backend matching name and an actionable unavailability reason if it cannot run.
func (r *Registry) Status(cfg *config.Config, name string) (Backend, string) {
	return r.status(cfg, name, name)
}

// status resolves backend by name and formats any unavailability message using shown instead of expanded env values.
func (r *Registry) status(cfg *config.Config, name, shown string) (Backend, string) {
	backend, ok := r.BackendOf(cfg, name)
	switch {
	case ok && backend.available(cfg):
		return backend, ""
	case !ok && name == Default:
		return backend, "Subagents cannot run because this build of icebath omits the default delegation method."
	case !ok:
		return backend, fmt.Sprintf("No enabled plugin or extension provides subagent method %s. Enable one in /plugins or /extensions, "+
			"or reset with /delegation default.", shown)
	}
	if backend.Unavailable != nil {
		if why := strings.TrimSpace(backend.Unavailable(cfg)); why != "" {
			return backend, fmt.Sprintf("Subagents cannot run with %s: %s Fix the setup, or reset with /delegation "+
				"default.", shown, strs.Full(why))
		}
	}
	return backend, fmt.Sprintf("Subagents cannot run with %s because its plugin reports it unavailable. Fix its setup, or reset with "+
		"/delegation default.", shown)
}

// Active returns the configured backend or a Refusal if it is unavailable.
func (r *Registry) Active(cfg *config.Config) (Backend, error) {
	backend, reason := r.status(cfg, Configured(cfg), configuredText(cfg))
	if reason != "" {
		return backend, &Refusal{Message: reason + " No subagent was started."}
	}
	return backend, nil
}

// Info describes a delegation backend and its availability status for listing.
type Info struct {
	Name, Title, Summary string
	Available            bool
	Reason               string
	// Full config keys registered for this backend's own settings section.
	Keys []string
}

// List returns all backends for cfg's profile, sorted alphabetically after Default.
func (r *Registry) List(cfg *config.Config) []Info {
	names := []string{Default}
	for _, backend := range r.Of(cfg) {
		if name := strings.ToLower(backend.Name); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names[1:])
	out := make([]Info, 0, len(names))
	for _, name := range names {
		backend, reason := r.Status(cfg, name)
		info := Info{Name: name, Title: cmp.Or(backend.Title, name), Summary: backend.Summary, Available: reason == "", Reason: reason}
		// Only statically registered backends expose their own config section.
		if fixed, ok := r.Backend(name); ok {
			for _, field := range fixed.own() {
				info.Keys = append(info.Keys, field.Key)
			}
		}
		out = append(out, info)
	}
	return out
}

type Delegation struct {
	Registry
}

func New(cfg *config.Config) *Delegation {
	d := &Delegation{}
	delegationconfig.Register(cfg, d.choices, owned{d})
	cfg.Guard(delegationconfig.Backend, config.Guard{Check: d.checkMethod})
	cfg.Guard(delegationconfig.RequestOverrides, config.Guard{Write: auxiliaryconfig.WriteFields(delegationconfig.RequestOverrides)})
	return d
}

// choices returns available delegation method options for the config UI.
func (d *Delegation) choices(values *config.Config) func() []config.Option {
	return func() []config.Option {
		var options []config.Option
		for _, info := range d.List(values) {
			if info.Available {
				options = append(options, config.Option{Value: info.Name, Title: info.Title, About: info.Summary})
			}
		}
		return options
	}
}

// checkMethod validates a delegation.backend setting value without leaking env var values in errors.
func (d *Delegation) checkMethod(cfg *config.Config, _ string, value any) error {
	// Evaluate the expanded value for availability, but report the raw ${VAR} reference in error text.
	written, _ := value.(string)
	name, _ := cfg.Expanded(value).(string)
	if name = strings.ToLower(strings.TrimSpace(name)); name == "" {
		return nil
	}
	shown := name
	if config.Referencing(written) {
		shown = strings.TrimSpace(written)
	}
	if _, reason := d.status(cfg, name, shown); reason != "" {
		return errors.New(reason)
	}
	return nil
}

// owned registers config sections for each backend's Fields under delegation.backends.
type owned struct{ d *Delegation }

func (owned) Prefixes() []string {
	return []string{delegationconfig.Backends}
}

func (o owned) Sections(*config.Config) []config.Section {
	var out []config.Section
	for _, backend := range o.d.Backends() {
		fields := backend.own()
		if len(fields) == 0 {
			continue
		}
		out = append(out, config.Section{Key: SettingsKey(backend.Name), Parent: delegationconfig.Key, Title: cmp.Or(backend.Title, backend.Name),
			About: backend.Summary, Settings: fields})
	}
	return out
}

// own returns b.Fields qualified under SettingsKey(b.Name), skipping blank or duplicate keys.
func (b Backend) own() []config.Setting {
	key := SettingsKey(b.Name)
	taken := map[string]bool{}
	var out []config.Setting
	for _, field := range b.Fields {
		name := strings.TrimSpace(field.Key)
		if name == "" || taken[name] {
			continue
		}
		taken[name] = true
		field.Key = key + "." + name
		out = append(out, field)
	}
	return out
}

// SettingsKey returns the config section key for backend name.
func SettingsKey(name string) string {
	return delegationconfig.Backends + "." + strings.ToLower(name)
}
