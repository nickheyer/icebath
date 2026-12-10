// Package delegation is what decides where the subagents an agent delegates tasks to run: backends that route each task to the model, the
// credentials and the profile its subagent runs on, replaceable by plugins, and the settings of delegation
package delegation

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/rs/zerolog/log"
	"github.com/spf13/cast"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Backend a blank or unset delegation.backend selects
const Default = "default"

// One task of a delegate_task call as a backend routes it
type Task struct {
	// Place of the task in its call
	Index   int
	Goal    string
	Context string
	// Values the model gave the parameters the backend declares, by name
	Params map[string]any
}

// Where one task's subagent runs. Every field left empty takes what the agent that delegated runs on
type Route struct {
	Model string
	// Provider of the profile, by its id
	Provider string
	// Fields added to every request of the subagent
	RequestOverrides map[string]any
	// How hard it thinks, none turning reasoning off
	ReasoningEffort string
	// Speed tier its requests ask for, such as fast, the task refused where the model on its route has none
	ServiceTier string
	// Speed its requests ask for where ServiceTier names none, such as the one the subagent settings give: normal speed where the model on
	// its route has no such tier. Empty for the speed of the session that started it
	Speed string
	// Fallback models as provider:model, where nil takes the Fallbacks choice and empty means none
	Fallbacks []string
	// Profile whose own main model, keys, reasoning and fallbacks it runs on
	Profile string
	// Name of the route in the results, such as the name of a pool
	Label string
	// The backend runs the subagent its own way, such as on another agent program or a fleet of machines it reaches: the subagent runs
	// on the provider route the run names, every field above left aside. nil for a subagent of the agent of icebath
	Runs *Run
}

// A subagent a backend runs its own way: the request format whose transport carries its turns, the address that transport finds what runs
// them by, the model it names, and what a user calls it, which the results and the screens say in place of the address
type Run struct {
	Mode    provider.APIMode
	Address string
	Model   string
	Title   string
}

// The route a subagent the backend runs its own way runs on: no provider of the profile, its address shown as the run's title
func (r Run) Route() provider.Route {
	return provider.Route{Model: r.Model, BaseURL: r.Address, Mode: r.Mode, Auth: provider.AuthNone, Address: provider.Written{As: r.Title, Read: r.Address}}
}

// The provider a subagent the backend runs its own way stands on, for what names where a session runs: none of the profile, shown by the
// run's title
func (r Run) Instance() provider.Instance {
	return provider.Instance{Spec: provider.Spec{DisplayName: r.Title, Mode: r.Mode}, Address: provider.Written{As: r.Title, Read: r.Address}, Known: true}
}

// Parameter a backend adds to the tasks of delegate_task
type Parameter struct {
	Name string
	// JSON schema of its value, an enum of which bounds the values a task may give
	Schema map[string]any
}

// Refusal of one task by a backend, its siblings still started: the text the model reads
type Refusal struct {
	Message string
}

func (r *Refusal) Error() string { return r.Message }

// Strategy turning a task into the route of its subagent, chosen by delegation.backend
type Backend struct {
	// Value of delegation.backend that selects it
	Name  string
	Title string
	// Line describing it in pickers
	Summary string
	// Whether it can run here. nil for always
	Available func(cfg *config.Config) bool
	// Why it can't run here, a sentence, for a backend that tells it, such as a variable it needs unset. nil for one that tells nothing
	Unavailable func(cfg *config.Config) string
	// Parameters it adds to each task of delegate_task. nil for none
	Parameters func(cfg *config.Config) []Parameter
	// What it adds to delegate_task's description. nil for nothing
	Description func(cfg *config.Config) string
	// Route of one task, a *Refusal refusing that task alone
	Route func(cfg *config.Config, task Task) (Route, error)
	// Settings of its own, each keyed by its name below delegation.backends and the backend's name, shown on its page once it is picked;
	// none for a backend that has none
	Fields []config.Setting
}

// Settings of the backend under delegation.backends, by its name. None when unset
func (b Backend) Settings(cfg *config.Config) map[string]any {
	backends, _ := cfg.Get(delegationconfig.Backends).(map[string]any)
	own, _ := backends[b.Name].(map[string]any)
	return own
}

// Task fields delegate_task owns, which no backend may declare as its own
var Reserved = map[string]bool{"goal": true, "context": true, "index": true, "output_schema": true, "images": true, "group": true, "role": true,
	"toolsets": true, "provider": true, "model": true}

var parameterName = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// Parameters the backend declares, in its order, without those named badly or reserved, which are logged
func (b Backend) Declared(cfg *config.Config) []Parameter {
	if b.Parameters == nil {
		return nil
	}
	var out []Parameter
	for _, p := range b.Parameters(cfg) {
		if !parameterName.MatchString(p.Name) || Reserved[p.Name] {
			log.Warn().Str("method", b.Name).Str("parameter", p.Name).Msg("A subagent method declares a task parameter with a name that " +
				"delegate_task reserves or rejects, so its tasks never receive it")
			continue
		}
		if p.Schema == nil {
			continue
		}
		out = append(out, p)
	}
	return out
}

// What the backend adds to delegate_task's description, trimmed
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

// Registrant whose backends come and go as it runs, such as those the extensions of a profile bring: its Backends has none, and the
// backends it brings a profile are listed again on every read, which reads no setting and starts nothing
type Live interface {
	Registrant
	Live(profile string) []Backend
}

// Backends the live registrants bring the profile now, those of the registries nested in this one among them
func (r *Registry) Live(profile string) []Backend {
	var backends []Backend
	for _, registrant := range r.registrants {
		if live, ok := registrant.(Live); ok {
			backends = append(backends, live.Live(profile)...)
		}
	}
	return backends
}

// Backends fixed once they are registered, then those the live registrants bring the profile of the settings now, one of a name a fixed
// one has left out
func (r *Registry) Of(cfg *config.Config) []Backend {
	backends := r.Backends()
	for _, backend := range r.Live(cfg.Profile()) {
		if !slices.ContainsFunc(backends, func(b Backend) bool { return strings.EqualFold(b.Name, backend.Name) }) {
			backends = append(backends, backend)
		}
	}
	return backends
}

// Backend of the name, false when no plugin brings one
func (r *Registry) Backend(name string) (Backend, bool) {
	for _, backend := range r.Backends() {
		if strings.EqualFold(backend.Name, name) {
			return backend, true
		}
	}
	return Backend{}, false
}

// Backend of the name the profile of the settings has, one its extensions bring among them. false when it has none
func (r *Registry) BackendOf(cfg *config.Config, name string) (Backend, bool) {
	for _, backend := range r.Of(cfg) {
		if strings.EqualFold(backend.Name, name) {
			return backend, true
		}
	}
	return Backend{}, false
}

// Backend delegation.backend names, the default when blank
func Configured(cfg *config.Config) string {
	return cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(delegationconfig.Backend))), Default)
}

// Backend delegation.backend names as the settings write it, every ${NAME} kept, the default when blank: what a refusal names
func configuredText(cfg *config.Config) string {
	if written := strings.TrimSpace(cast.ToString(cfg.Written(delegationconfig.Backend))); config.Referencing(written) {
		return written
	}
	return Configured(cfg)
}

// The backend of the name and, when it can't run here, why with what to do about it
func (r *Registry) Status(cfg *config.Config, name string) (Backend, string) {
	return r.status(cfg, name, name)
}

// The backend of the name as Status gives it, why it can't run naming it as shown: as the settings write it where they name it by a
// reference to a variable, never with the value of the variable
func (r *Registry) status(cfg *config.Config, name, shown string) (Backend, string) {
	backend, ok := r.BackendOf(cfg, name)
	switch {
	case ok && backend.available(cfg):
		return backend, ""
	case !ok && name == Default:
		return backend, "Subagents can't run, because this build of icebath leaves out the usual way to run them."
	case !ok:
		return backend, fmt.Sprintf("No plugin or extension that is turned on runs subagents with %s. Install or turn on a plugin that runs "+
			"them in /plugins or an extension in /extensions, or go back to the built-in method with /delegation default.", shown)
	}
	if backend.Unavailable != nil {
		if why := strings.TrimSpace(backend.Unavailable(cfg)); why != "" {
			return backend, fmt.Sprintf("Subagents can't run with %s here: %s Fix that, or go back to the built-in method with /delegation "+
				"default.", shown, strs.Full(why))
		}
	}
	return backend, fmt.Sprintf("Subagents can't run with %s here, because its plugin says it can't. Fix its setup, or go back to the "+
		"built-in method with /delegation default.", shown)
}

// Backend the settings select, a refusal naming it and the fix when it can't run
func (r *Registry) Active(cfg *config.Config) (Backend, error) {
	backend, reason := r.status(cfg, Configured(cfg), configuredText(cfg))
	if reason != "" {
		return backend, &Refusal{Message: reason + " No subagent was started."}
	}
	return backend, nil
}

// A backend as the methods are listed, unavailable ones with why
type Info struct {
	Name, Title, Summary string
	Available            bool
	Reason               string
	// Full keys of the settings of its own that its section registers, which a settings editor may write
	Keys []string
}

// Every backend of the profile of the settings, those its extensions bring among them, the default first and the rest by name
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
		// Only a backend fixed once it is registered has a section of its own settings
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

// Methods that can run for the profile of the values, the choices of Method: the same answer /delegation gives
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

// Refusal of a method that can't run for the profile, with why and what to do about it
func (d *Delegation) checkMethod(cfg *config.Config, _ string, value any) error {
	// A method written as a reference to a variable is judged by the method the variable names, as it is read, and named as it is written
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

// Sections of the settings each backend declares of its own, under delegation.backends and its name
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

// Settings the backend declares of its own as its section registers them, each keyed in full below SettingsKey, in its order: one with a
// blank key, or with the key of one before it, is left out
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

// Key of the section of a backend's own settings
func SettingsKey(name string) string {
	return delegationconfig.Backends + "." + strings.ToLower(name)
}
