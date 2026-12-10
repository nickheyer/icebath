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

// Side job a feature runs on a model of its own rather than the session's, such as describing an image or titling a session. Its settings
// are kept under auxiliary and its name: the provider, model and endpoint it runs on, how long it may take, how hard the model thinks, and
// where it falls back to
type Task struct {
	Name  string
	Title string
	About string
	// Place of its section among the helper models, lowest first. One of no place after the rest
	Order int
	// Seconds a call may go without output when the task's timeout is not set, 30 when none is given
	Timeout int
	// Least time a call gets whatever the timeout setting says, unless the caller names its own, such as a summary of a long session that a
	// reasoning model takes minutes to write. A task whose time limit follows its base task's keeps the base's floor too
	Least time.Duration
	// Sends the caller's output cap on every route, such as an adviser whose answer is held short. Other tasks send it only where the route
	// needs one, and elsewhere the provider's own cap applies, since a tight cap cuts a reasoning model off
	Capped bool
	// Task whose settings this one takes for those it leaves unset. Naming its own provider, model or endpoint drops every route setting of
	// that task
	Inherit string
	// Needs a model that sees images
	Vision bool
	// On the critical path: a call that timed out once its reply began, at its ceiling, in the transport, or silent on a server of this
	// computer falls back at once rather than trying the same provider again. A remote model silent until the time limit is tried again
	Critical bool
	// Reasoning effort the task runs at when its setting is unset, such as none for a task that must answer fast. Empty for the model's own
	Effort string
	// Runs as a session of its own through the runner host rather than as a call, such as the curator's merge pass: only its provider, one
	// of the profile's, its model, its reasoning effort and its speed apply, the profile's own model when it names none
	Session bool
	// More settings the task keeps, keyed by their names below the task's own
	Settings []config.Setting
	// What its provider, model and extra request fields are until the user sets them, such as the model an extension's task runs best
	// on: a provider of the profile by name, one of its models, fields as they are sent. Empty for the choice every task starts from
	Provider, Model string
	Extra           map[string]any
	// What brought it, as a user reads it, such as the extension acme. Empty for icebath's own
	From string
}

// Key of one of the task's settings
func (t Task) Key(name string) string {
	return auxiliaryconfig.Key + "." + t.Name + "." + name
}

// How long a call of the task may go without output when its time limit is not set: its Timeout, 30 seconds when it names none
func (t Task) limit() time.Duration {
	return time.Duration(cmp.Or(t.Timeout, 30)) * time.Second
}

// What a task run as a session of its own is held to by the profile's settings: the provider it names among the profile's, its model and
// its reasoning effort, each empty where the session falls back to its own. And the word of its speed, normal where the settings name
// none, since work nobody waits on never takes the faster tiers the profile's Speed asks for. Missing names a provider the settings name
// that the profile no longer has, which then gives way with the model chosen for it
type Holding struct {
	Provider, Model, Effort, Speed string
	Missing                        string
}

// What the profile's settings hold the task of the name to, for a task run as a session of its own through the runner host. A provider
// that is missing as the settings write it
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
		// The provider that is not there is named as the settings write it, never with the value of a variable it names
		return Holding{Effort: held.Effort, Speed: held.Speed,
			Missing: strings.TrimSpace(cast.ToString(cfg.Written(task.Key(auxiliaryconfig.Provider))))}
	}
	held.Provider = instance.ID
	return held
}

type Registrant interface {
	Tasks() []Task
}

// Registrant whose tasks come and go as it runs, such as those the extensions of a profile bring: its Tasks has none, and the tasks it
// brings a profile are listed again on every read, quickly and starting nothing
type Live interface {
	Registrant
	Live(profile string) []Task
}

type Registry struct {
	registrants []Registrant
	// Host the registry is part of
	host *Auxiliary
	// Registry this one was registered into, which holds what it registers. nil for the host's own
	into *Registry
	// What the calls learned, for a registry of no host
	once sync.Once
	own  *learning
}

// Adds a registrant to the host's one list. A registry registered into another hands over its registrants once, and from then on
// registers into the host and answers as the host does, so no list is nested in another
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

// The registry that holds every registrant: the host's own, which every registry registered into it answers through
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

// Tasks the live registrants bring the profile now
func (r *Registry) Live(profile string) []Task {
	var tasks []Task
	for _, registrant := range r.root().registrants {
		if live, ok := registrant.(Live); ok {
			tasks = append(tasks, live.Live(profile)...)
		}
	}
	return tasks
}

// Tasks of the profile of the settings: the fixed ones, then those the live registrants bring it, one whose name a task before it has
// left out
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

// Task registered under the name
func (r *Registry) Task(name string) (Task, bool) {
	for _, task := range r.Tasks() {
		if task.Name == name {
			return task, true
		}
	}
	return Task{}, false
}

// Task of the profile of the settings under the name: a fixed one, or one a live registrant brings the profile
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
	// What is known of models, such as which see images and which a kind runs side jobs on images with
	models *models.Models
	// Hook points that hear of each attempt of a call
	hooks *hooks.Hooks
	// What the calls of each task of each profile took in this process
	spent tallies
	// What the calls of every task learned as they went, one for the whole process
	learning *learning
	// Providers the tasks run on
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

// Catalog returns what is known of models, which the tasks' routes and the doctor's checks read.
func (a *Auxiliary) Catalog() *models.Models {
	return a.models
}

// Name a user knows the provider of the id by, the id itself for one the profile does not have
func (a *Auxiliary) ProviderTitle(cfg *config.Config, id string) string {
	if instance, ok := a.providers.Instance(cfg, id); ok {
		return instance.Label()
	}
	return id
}

// Adds a registrant. A registry registered into the host reaches it through its tasks
func (a *Auxiliary) Register(registrant Registrant) {
	if nested, ok := registrant.(*Registry); ok {
		nested.host = a
	}
	a.Registry.Register(registrant)
}

// What is known of models, nil for tasks of no host
func (r *Registry) catalog() *models.Models {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.models
}

// Hook points of the host, nil for tasks of no host
func (r *Registry) hooking() *hooks.Hooks {
	if r == nil || r.host == nil {
		return nil
	}
	return r.host.hooks
}

// One settings section for each task registered, under the helper models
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

// Place of the section of a task that names none, after those that do
const unplaced = 1000

// unsetStall is every task's default stall limit.
const unsetStall = time.Minute

// settings returns a task's settings, everyday ones first.
func (s sections) settings(values *config.Config, task Task) []config.Setting {
	choice, timeout, stall, speedDefault := auxiliaryconfig.Auto, task.limit(), unsetStall, provider.SpeedNormal
	// follows returns the key that an unset setting follows.
	follows := func(string) string { return "" }
	inherits := false
	if task.Inherit != "" {
		_, inherits = s.tasks.TaskOf(values, task.Inherit)
	}
	// An inheriting task follows its base task's settings but provider, model and effort.
	// The reader inherits those three only while the task names no route.
	if inherits {
		choice, timeout, stall, speedDefault = "", 0, 0, ""
		follows = Task{Name: task.Inherit}.Key
	}
	help := ""
	if task.Least > 0 {
		help = "A call always gets at least " + strs.Span(task.Least) + "."
	}
	// Each Help says in one sentence what an empty route setting does
	providerHelp, modelHelp, effortHelp := "", "Leave empty to use the session's model on Automatic, or the provider's default for this job.",
		"Empty leaves it to the model."
	if inherits {
		providerHelp = "Leave empty to use the parent job's provider."
		modelHelp = "Leave empty to use the parent job's model when no provider or model is set here."
		effortHelp = "Leave empty to use the parent job's effort when no provider or model is set here."
	}
	options := s.providers.Options(values)
	extra := map[string]any{}
	maps.Copy(extra, task.Extra)
	speed := config.Setting{Key: auxiliaryconfig.Speed, Title: "Speed", About: "How fast the provider serves this job, and at what price.",
		Help: "Slow asks for the cheaper tier a provider keeps for work that can wait, such as OpenAI's flex. A model without the tier runs " +
			"at normal speed.", Default: speedDefault, Empty: inherits, Follows: follows(auxiliaryconfig.Speed), Advanced: true,
		Options: provider.SpeedOptions(provider.NormalSpeed)}
	effort := config.Setting{Key: auxiliaryconfig.ReasoningEffort, Title: "Reasoning effort", About: "How much the model thinks before it answers.",
		Help: effortHelp, Default: task.Effort, Empty: true, Options: provider.EffortChoices, Picks: auxiliaryconfig.PickEffort, Advanced: true}
	common := []config.Setting{
		{Key: auxiliaryconfig.Provider, Title: "Provider", About: "Which provider runs this job.", Help: providerHelp,
			Default: cmp.Or(task.Provider, choice), Empty: inherits, Picks: providerconfig.PickProvider,
			Options: func() []config.Option {
				return append([]config.Option{
					{Value: auxiliaryconfig.Auto, Title: "Automatic", About: "The session's model first, then the fallback models"},
					{Value: auxiliaryconfig.Main, Title: "Session", About: "The session's provider"}}, options()...)
			}},
		{Key: auxiliaryconfig.Model, Title: "Model", About: "The model that does this job.", Help: modelHelp, Default: task.Model, Empty: true,
			Picks: providerconfig.PickModel},
		{Key: auxiliaryconfig.Timeout, Title: "Time limit", About: "How long a call may wait for the first output of the model.", Help: help,
			Default: timeout, Empty: inherits, Follows: follows(auxiliaryconfig.Timeout), Min: config.Bound(time.Second), Advanced: true},
		{Key: auxiliaryconfig.NoProgressTimeout, Title: "Stall limit", About: "How long a reply may pause once it has started.", Default: stall,
			Empty: inherits, Follows: follows(auxiliaryconfig.NoProgressTimeout), Min: config.Bound(time.Second), Advanced: true},
		effort,
		speed,
		{Key: auxiliaryconfig.ExtraBody, Title: "Extra request fields", About: "Fields added verbatim to every request this job makes.",
			Default: extra, Empty: inherits, Follows: follows(auxiliaryconfig.ExtraBody), Entry: &config.Entry{Noun: "field", Name: "Field name",
				Fields: []config.Setting{auxiliaryconfig.RequestField}}, Advanced: true},
		{Key: auxiliaryconfig.FallbackChain, Title: "Fallback models", About: "Models to try in order when this job fails.", Default: []string{},
			Empty: true, Follows: follows(auxiliaryconfig.FallbackChain), Picks: providerconfig.PickModel, Ordered: true,
			Entry: &config.Entry{Noun: "model"}, Advanced: true},
	}
	// A job run as a session of its own takes only the provider, model, effort and speed a session can be held to
	if task.Session {
		common = []config.Setting{
			{Key: auxiliaryconfig.Provider, Title: "Provider", About: "Which provider runs this job.",
				Default: cmp.Or(task.Provider, auxiliaryconfig.Auto), Picks: providerconfig.PickProvider, Options: func() []config.Option {
					return append([]config.Option{{Value: auxiliaryconfig.Auto, Title: "Automatic", About: "The provider the profile runs on"}},
						options()...)
				}},
			{Key: auxiliaryconfig.Model, Title: "Model", About: "The model that does this job.", Help: modelHelp, Default: task.Model, Empty: true,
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

// A write of a task's settings: its extra request fields, the whole set, one field or a value inside one, kept with each value read as it
// is sent. Its provider kept by its id whatever a user typed for it. Its fallback models each kept as "<provider id>:<model>"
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
