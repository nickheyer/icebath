package auxiliary

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	"github.com/nickheyer/icebath/v2/internal/provider/target"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Task defines a background job that runs on its own model rather than the session model
// (for example, describing an image or titling a session). Its settings live under auxiliary.<name>.
type Task struct {
	Name  string
	Title string
	About string
	// Sort order among helper model sections (lowest first; 0 places after ordered tasks).
	Order int
	// Default response timeout in seconds when the task timeout is unset (defaults to 30).
	Timeout int
	// Minimum timeout floor applied unless the caller sets a timeout (for example, long session summaries).
	// Inheriting tasks also inherit their parent task's floor.
	Least time.Duration
	// Forwards the caller's MaxTokens cap on every route rather than only where required.
	Capped bool
	// Parent task name to inherit unset settings from. Setting a custom provider, model, or URL
	// clears inherited routing settings.
	Inherit string
	// Requires a model that supports image inputs.
	Vision bool
	// Critical marks latency-sensitive tasks that fall back immediately on mid-stream timeouts,
	// ceilings, transport timeouts, or local idle timeouts instead of retrying the same provider.
	Critical bool
	// Default reasoning effort when unset (for example, "none" for fast tasks, or empty to use the model default).
	Effort string
	// Session runs the task in an isolated session via the runner host rather than a direct call, so
	// only provider, model, effort, and speed settings apply.
	Session bool
	// Additional task-specific settings keyed under the task prefix.
	Settings []config.Setting
	// Default provider ID, model ID, and extra request fields used until overridden.
	Provider, Model string
	Extra           map[string]any
	// Human-readable source label (for example, extension "acme"), or empty for built-in tasks.
	From string
}

// Key returns the full configuration key for a setting under this task.
func (t Task) Key(name string) string {
	return auxiliaryconfig.Key + "." + t.Name + "." + name
}

// limit returns the default response timeout, falling back to 30 seconds.
func (t Task) limit() time.Duration {
	return time.Duration(cmp.Or(t.Timeout, 30)) * time.Second
}

// Holding captures resolved provider, model, effort, and speed overrides for a session-backed task,
// plus any missing configured provider name.
type Holding struct {
	Provider, Model, Effort, Speed string
	Missing                        string
}

// Held resolves the configured overrides for a session-backed task.
func Held(cfg *config.Config, providers *provider.Registry, name string) Holding {
	task := Task{Name: name}
	held := Holding{Model: strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Model))),
		Effort: strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.ReasoningEffort))),
		Speed:  cmp.Or(strings.ToLower(strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Speed)))), provider.SpeedNormal)}
	named := strings.TrimSpace(cfg.GetString(task.Key(auxiliaryconfig.Provider)))
	if named == "" || named == auxiliaryconfig.Auto || named == auxiliaryconfig.Main {
		return held
	}
	instance, ok := providers.Instance(cfg, named)
	if !ok {
		// If the provider is missing, retain the raw configured value (including unexpanded env vars).
		return Holding{Effort: held.Effort, Speed: held.Speed,
			Missing: strings.TrimSpace(cast.ToString(cfg.Written(task.Key(auxiliaryconfig.Provider))))}
	}
	held.Provider = instance.ID
	return held
}

type Registrant interface {
	Tasks() []Task
}

// Live is a Registrant that provides dynamic per-profile tasks and must be cheap to list.
type Live interface {
	Registrant
	Live(profile string) []Task
}

type Registry struct {
	registrants []Registrant
	// Owning Auxiliary instance.
	host *Auxiliary
	// Parent registry when nested, or nil on the root registry.
	into *Registry
	// Per-registry outage tracker used when no Auxiliary host is attached.
	once sync.Once
	own  *learning
}

// Register adds a registrant to the root registry. Nested registries transfer their existing
// entries and forward future calls so lists never nest.
func (r *Registry) Register(registrant Registrant) {
	root := r.root()
	if nested, ok := registrant.(*Registry); ok {
		if nested.root() == root {
			return
		}
		held := nested.registrants
		nested.registrants, nested.into = nil, root
		if nested.host == nil {
			nested.host = root.host
		}
		root.registrants = append(root.registrants, held...)
		return
	}
	root.registrants = append(root.registrants, registrant)
}

// root returns the top-level registry.
func (r *Registry) root() *Registry {
	for r.into != nil {
		r = r.into
	}
	return r
}

func (r *Registry) Tasks() []Task {
	var tasks []Task
	for _, registrant := range r.root().registrants {
		tasks = append(tasks, registrant.Tasks()...)
	}
	return tasks
}

// Live returns dynamic tasks currently provided for profile.
func (r *Registry) Live(profile string) []Task {
	var tasks []Task
	for _, registrant := range r.root().registrants {
		if live, ok := registrant.(Live); ok {
			tasks = append(tasks, live.Live(profile)...)
		}
	}
	return tasks
}

// Returns all fixed and live tasks for cfg's profile, deduplicated by name.
func (r *Registry) Of(cfg *config.Config) []Task {
	tasks := r.Tasks()
	if cfg == nil {
		return tasks
	}
	taken := map[string]bool{}
	for _, task := range tasks {
		taken[task.Name] = true
	}
	for _, task := range r.Live(cfg.Profile()) {
		if !taken[task.Name] {
			taken[task.Name] = true
			tasks = append(tasks, task)
		}
	}
	return tasks
}

// Task returns the fixed task registered with name.
func (r *Registry) Task(name string) (Task, bool) {
	for _, task := range r.Tasks() {
		if task.Name == name {
			return task, true
		}
	}
	return Task{}, false
}

// TaskOf returns the fixed or live task registered with name for cfg's profile.
func (r *Registry) TaskOf(cfg *config.Config, name string) (Task, bool) {
	for _, task := range r.Of(cfg) {
		if task.Name == name {
			return task, true
		}
	}
	return Task{}, false
}

type Auxiliary struct {
	Registry
	// Model metadata catalog (capabilities, vision models, pricing).
	models *models.Models
	// Hook dispatcher invoked around each call attempt.
	hooks *hooks.Hooks
	// Per-profile, per-task usage tallies for this process.
	spent tallies
	// Process-wide temporary route outage tracker.
	learning *learning
	// Configured provider registry.
	providers *provider.Registry
}

func New(cfg *config.Config, providers *provider.Registry, catalog *models.Models, points *hooks.Hooks) *Auxiliary {
	a := &Auxiliary{models: catalog, hooks: points, spent: tallies{kept: map[tallyKey]*tally{}}, learning: newLearning(), providers: providers}
	a.Registry.host = a
	auxiliaryconfig.Register(cfg, sections{tasks: &a.Registry, providers: providers})
	resolver := target.Resolver{Providers: providers}
	cfg.Guard(auxiliaryconfig.Key, config.Guard{Write: func(cfg *config.Config, key string, value any) (bool, error) {
		return write(resolver, cfg, key, value)
	}})
	return a
}

// Catalog returns the model metadata catalog used by task routing and doctor checks.
func (a *Auxiliary) Catalog() *models.Models {
	return a.models
}

// ProviderTitle returns the display label for provider id, or id if unconfigured.
func (a *Auxiliary) ProviderTitle(cfg *config.Config, id string) string {
	if instance, ok := a.providers.Instance(cfg, id); ok {
		return instance.Label()
	}
	return id
}

// Register attaches a registrant to the Auxiliary host.
func (a *Auxiliary) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// catalog returns the host's model catalog, or nil if unattached.
func (r *Registry) catalog() *models.Models {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.models
}

// hooking returns the host's hook dispatcher, or nil if unattached.
func (r *Registry) hooking() *hooks.Hooks {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.hooks
}

// sections exposes one configuration section per registered task under auxiliary.
type sections struct {
	tasks     *Registry
	providers *provider.Registry
}

func (sections) Prefixes() []string {
	return []string{auxiliaryconfig.Key}
}

func (s sections) Sections(values *config.Config) []config.Section {
	var out []config.Section
	for _, task := range s.tasks.Of(values) {
		out = append(out, config.Section{Key: auxiliaryconfig.Key + "." + task.Name, Parent: auxiliaryconfig.Key, Title: task.Title, About: task.About,
			Order: cmp.Or(task.Order, unplaced), Settings: s.settings(values, task)})
	}
	return out
}

// unplaced is the default sort order for tasks without an explicit Order.
const unplaced = 1000

// unsetStall is the default stall timeout for tasks.
const unsetStall = time.Minute

// settings builds the configuration fields for task, placing everyday settings before advanced settings.
func (s sections) settings(values *config.Config, task Task) []config.Setting {
	choice, timeout, stall, speedDefault := auxiliaryconfig.Auto, task.limit(), unsetStall, provider.SpeedNormal
	// follows returns the inherited setting key when task inherits from a registered parent.
	follows := func(string) string { return "" }
	inherits := false
	if task.Inherit != "" {
		_, inherits = s.tasks.TaskOf(values, task.Inherit)
	}
	// Inheriting tasks follow parent settings except provider, model, and effort, which apply only while unpinned.
	if inherits {
		choice, timeout, stall, speedDefault = "", 0, 0, ""
		follows = Task{Name: task.Inherit}.Key
	}
	help := ""
	if task.Least > 0 {
		help = "A call always gets at least " + strs.Span(task.Least) + "."
	}
	// Help strings explaining empty-value fallback behavior.
	providerHelp, modelHelp, effortHelp := "", "Leave empty to use the session model on Automatic, or the provider default for this job.",
		"Leave empty to use the model default."
	if inherits {
		providerHelp = "Leave empty to use the parent job's provider."
		modelHelp = "Leave empty to use the parent job's model when no provider or model is set here."
		effortHelp = "Leave empty to use the parent job's effort when no provider or model is set here."
	}
	options := s.providers.Options(values)
	extra := map[string]any{}
	maps.Copy(extra, task.Extra)
	speed := config.Setting{Key: auxiliaryconfig.Speed, Title: "Speed", About: "How fast the provider serves this job, and at what price.",
		Help: "Slow requests the cheaper tier a provider offers for work that can wait, such as OpenAI's flex. Models without that tier run " +
			"at normal speed.", Default: speedDefault, Empty: inherits, Follows: follows(auxiliaryconfig.Speed), Advanced: true,
		Options: provider.SpeedOptions(provider.NormalSpeed)}
	effort := config.Setting{Key: auxiliaryconfig.ReasoningEffort, Title: "Reasoning effort", About: "How much the model thinks before answering.",
		Help: effortHelp, Default: task.Effort, Empty: true, Options: provider.EffortChoices, Picks: auxiliaryconfig.PickEffort, Advanced: true}
	common := []config.Setting{
		{Key: auxiliaryconfig.Provider, Title: "Provider", About: "Which provider runs this job.", Help: providerHelp,
			Default: cmp.Or(task.Provider, choice), Empty: inherits, Picks: providerconfig.PickProvider,
			Options: func() []config.Option {
				return append([]config.Option{
					{Value: auxiliaryconfig.Auto, Title: "Automatic", About: "Session model first, then fallback models"},
					{Value: auxiliaryconfig.Main, Title: "Session", About: "Current session provider"}}, options()...)
			}},
		{Key: auxiliaryconfig.Model, Title: "Model", About: "Model used for this job.", Help: modelHelp, Default: task.Model, Empty: true,
			Picks: providerconfig.PickModel},
		{Key: auxiliaryconfig.Timeout, Title: "Time limit", About: "How long a call waits for the model's first output.", Help: help,
			Default: timeout, Empty: inherits, Follows: follows(auxiliaryconfig.Timeout), Min: config.Bound(time.Second), Advanced: true},
		{Key: auxiliaryconfig.NoProgressTimeout, Title: "Stall limit", About: "How long a reply may pause after it has started.", Default: stall,
			Empty: inherits, Follows: follows(auxiliaryconfig.NoProgressTimeout), Min: config.Bound(time.Second), Advanced: true},
		effort,
		speed,
		{Key: auxiliaryconfig.ExtraBody, Title: "Extra request fields", About: "Fields added verbatim to every request for this job.",
			Default: extra, Empty: inherits, Follows: follows(auxiliaryconfig.ExtraBody), Entry: &config.Entry{Noun: "field", Name: "Field name",
				Fields: []config.Setting{auxiliaryconfig.RequestField}}, Advanced: true},
		{Key: auxiliaryconfig.FallbackChain, Title: "Fallback models", About: "Models to try in order when this job fails.", Default: []string{},
			Empty: true, Follows: follows(auxiliaryconfig.FallbackChain), Picks: providerconfig.PickModel, Ordered: true,
			Entry: &config.Entry{Noun: "model"}, Advanced: true},
	}
	// Session-backed tasks only accept provider, model, effort, and speed overrides.
	if task.Session {
		common = []config.Setting{
			{Key: auxiliaryconfig.Provider, Title: "Provider", About: "Which provider runs this job.",
				Default: cmp.Or(task.Provider, auxiliaryconfig.Auto), Picks: providerconfig.PickProvider, Options: func() []config.Option {
					return append([]config.Option{{Value: auxiliaryconfig.Auto, Title: "Automatic", About: "Current profile provider"}},
						options()...)
				}},
			{Key: auxiliaryconfig.Model, Title: "Model", About: "Model used for this job.", Help: modelHelp, Default: task.Model, Empty: true,
				Picks: providerconfig.PickModel},
			effort,
			speed,
		}
	}
	var everyday, advanced []config.Setting
	for _, setting := range task.Settings {
		if setting.Advanced {
			advanced = append(advanced, setting)
		} else {
			everyday = append(everyday, setting)
		}
	}
	settings := slices.Concat(everyday, common, advanced)
	for i := range settings {
		settings[i].Key = task.Key(settings[i].Key)
	}
	return settings
}

// write normalizes task setting writes: extra fields are parsed as JSON when valid,
// provider IDs are canonicalized, and fallback lists are normalized to "<provider id>:<model>".
func write(resolver target.Resolver, cfg *config.Config, key string, value any) (bool, error) {
	parts := strings.Split(key, ".")
	switch {
	case len(parts) == 2:
		fields, ok := value.(map[string]any)
		if !ok {
			return false, nil
		}
		kept := maps.Clone(fields)
		if provider, ok := kept[auxiliaryconfig.Provider]; ok {
			kept[auxiliaryconfig.Provider] = resolver.ProviderValue(cfg, provider, auxiliaryconfig.Auto, auxiliaryconfig.Main)
			if err := resolver.CheckProvider(cfg, kept[auxiliaryconfig.Provider], auxiliaryconfig.Auto, auxiliaryconfig.Main); err != nil {
				return false, err
			}
		}
		if chain, ok := kept[auxiliaryconfig.FallbackChain]; ok {
			list, err := resolver.CanonicalList(cfg, chain)
			if err != nil {
				return false, err
			}
			kept[auxiliaryconfig.FallbackChain] = list
		}
		return true, cfg.Set(key, kept)
	case len(parts) < 3:
		return false, nil
	case parts[2] == auxiliaryconfig.ExtraBody:
		return auxiliaryconfig.WriteFields(strings.Join(parts[:3], "."))(cfg, key, value)
	case len(parts) == 3 && parts[2] == auxiliaryconfig.Provider:
		return resolver.ProviderGuard(auxiliaryconfig.Auto, auxiliaryconfig.Main).Write(cfg, key, value)
	case len(parts) == 3 && parts[2] == auxiliaryconfig.FallbackChain:
		return resolver.ListGuard().Write(cfg, key, value)
	}
	return false, nil
}
