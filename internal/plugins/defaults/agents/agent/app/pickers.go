package app

import (
	"cmp"
	"context"
	"strings"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/delegation"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerapp "github.com/nickheyer/icebath/v2/internal/provider/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Returns the provider and model that a model setting keeps beside the key, such as delegation.model beside delegation.reasoning_effort.
// When that setting group sets neither, it returns the agent provider and model. A provider value that refers to no profile provider, such
// as Automatic, counts as empty. Both values are resolved for use, so a value written as ${NAME} becomes the variable's value. shown is the
// raw model text from the setting, which is the text the user sees
func (d *desk) modelAt(ctx context.Context, profile, key string) (name, model, shown string) {
	prefix := key[:strings.LastIndex(key, ".")+1]
	used := func(key string) string {
		value, err := app.Used(ctx, d.settings, key, profile)
		if err != nil {
			return ""
		}
		return plain(value)
	}
	written := func(key string) string {
		response, err := d.settings.Get(ctx, &configv1.GetRequest{Key: key, Profile: profile})
		if err != nil {
			return ""
		}
		return plain(response.GetSetting().GetValue())
	}
	name, model, shown = used(prefix+"provider"), used(prefix+"model"), written(prefix+"model")
	if name == auxiliaryconfig.Auto || name == auxiliaryconfig.Main {
		name = ""
	}
	if model == "" && name == "" && prefix != agentconfig.Key+"." {
		name, model, shown = used(agentconfig.Provider), used(agentconfig.Model), written(agentconfig.Model)
	}
	return name, model, shown
}

// Returns the model details that the provider lists. An empty name picks the first ready provider, and an empty model picks that
// provider's default model. It returns nil when the provider has no details for the model
func (d *desk) modelDetail(ctx context.Context, profile, name, model string) *providerv1.Model {
	listed, err := d.providers.List(ctx, &providerv1.ListRequest{Profile: profile})
	if err != nil {
		return nil
	}
	var entry *providerv1.Provider
	for _, each := range listed.GetProviders() {
		if each.GetName() == name || name == "" && entry == nil && providerapp.Ready(each) {
			entry = each
		}
	}
	if entry == nil {
		return nil
	}
	model = cmp.Or(model, entry.GetDefaultModel())
	response, err := d.providers.Models(ctx, &providerv1.ModelsRequest{Provider: entry.GetName(), Profile: profile})
	if err != nil {
		return nil
	}
	for _, detail := range response.GetDetails() {
		if detail.GetId() == model {
			return detail
		}
	}
	return nil
}

// Returns the reasoning effort choices for a model: the efforts the model lists, or every effort when the model has no effort list, and a
// choice to skip reasoning when the model allows that. It returns an empty list for a model that does not support reasoning
func effortChoices(detail *providerv1.Model) []tui.Choice {
	var choices []tui.Choice
	if detail != nil && detail.Reasoning != nil && !detail.GetReasoning() {
		return choices
	}
	offered := detail.GetEfforts()
	if len(offered) == 0 {
		offered = provider.Efforts
	}
	for _, effort := range offered {
		if effort != "none" {
			choices = append(choices, tui.Choice{ID: effort, Title: effortTitle(effort)})
		}
	}
	if !detail.GetMandatoryReasoning() {
		choices = append(choices, tui.Choice{ID: "none", Title: effortTitle("none"), Detail: "Answers without thinking first"})
	}
	return choices
}

// chooseEffort lists the model's reasoning effort levels on the hub for the user to pick, with the current effort marked, and passes the
// picked effort to done. While an effort is set, the empty key runs the ask's Empty. The model is looked up by its name, and shown is the
// model name from its setting. The note under the hub says the model is being looked up until the list appears.
func (d *desk) chooseEffort(kit *tui.Kit, hub *cards.Hub, ask tui.Ask, name, model, shown string, current string,
	done func(effort string) tea.Cmd) tea.Cmd {
	lookingUp(hub)
	return tui.Async(func() func() tea.Cmd {
		detail := d.modelDetail(kit.Env.Ctx, ask.Profile, name, model)
		return func() tea.Cmd {
			lookedUp(hub)
			// The model's name can come with the session, so it goes through safeLine
			intro := []string{"How hard the model thinks before it answers."}
			if shown := safeLine(shown); shown != "" {
				intro = []string{"How hard " + shown + " thinks before it answers."}
			}
			choices := effortChoices(detail)
			if len(choices) == 0 {
				intro = append(intro, "This model does not support reasoning effort.")
			}
			return kit.PickAsked(hub, ask, "Reasoning effort", intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
				return done(choice.ID)
			})
		}
	})
}

// pickOwn lists the choices for a session value that can override the profile value, with the active value marked.
// While the session has its own value, the empty key clears that value: done gets an empty id, and the session uses the profile value again.
func pickOwn(kit *tui.Kit, hub *cards.Hub, title string, intro []string, choices []tui.Choice, inForce string, own bool,
	done func(id string) tea.Cmd) tea.Cmd {
	var ask tui.Ask
	if own {
		ask.Empty = func() tea.Cmd { return done("") }
	}
	return kit.PickAsked(hub, ask, title, intro, "choose", choices, inForce, func(choice tui.Choice) tea.Cmd { return done(choice.ID) })
}

// Shows a note under the hub while icebath looks up the model's reasoning efforts, before their list can show
func lookingUp(hub *cards.Hub) {
	if hub != nil {
		hub.Busy("Looking up the model's reasoning efforts...")
	}
}

// Clears the lookup note once the list shows, unless another note replaced it meanwhile
func lookedUp(hub *cards.Hub) {
	if hub != nil && hub.Waiting() {
		hub.Quiet()
	}
}

// Returns the picker for a reasoning effort setting, which lists the efforts that the setting's model supports
func (d *desk) effortPicker() tui.Picker {
	return tui.Picker{Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		lookingUp(hub)
		return tui.Async(func() func() tea.Cmd {
			name, model, shown := d.modelAt(kit.Env.Ctx, ask.Profile, ask.Key)
			// The marked effort is the setting value exactly as written, so no effort is marked when the value refers to a variable
			current := plain(ask.Values[ask.Key])
			return func() tea.Cmd {
				return d.chooseEffort(kit, hub, ask, name, model, shown, current, func(effort string) tea.Cmd {
					return picked(ask, quoted(effort))
				})
			}
		})
	}}
}

// Returns the picked value to the asker, which keeps the value and ends the job
func picked(ask tui.Ask, value string) tea.Cmd {
	return ask.Done(map[string]string{ask.Key: value})
}

// Returns the display name for each provider in the profile, keyed by provider name, for the rows that show providers
func (d *desk) providerNames(ctx context.Context, profile string) map[string]string {
	names := map[string]string{}
	if listed, err := d.providers.List(ctx, &providerv1.ListRequest{Profile: profile}); err == nil {
		for _, entry := range listed.GetProviders() {
			names[entry.GetName()] = entry.GetDisplayName()
		}
	}
	return names
}

// Returns the picker for the subagent method, which lists the methods that can run and marks the method in use. Picking a method with its
// own settings opens its page, where the user can switch to it and change its settings. Picking any other method uses it at once
func (d *desk) methodPicker() tui.Picker {
	return tui.Picker{Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		options := configapp.NewRows(kit, hub, d.settings, ask.Profile)
		if hub != nil {
			hub.Busy("Reading the methods...")
		}
		return options.Load(func() tea.Cmd {
			if hub != nil && hub.Waiting() {
				hub.Quiet()
			}
			setting := options.Setting(ask.Key)
			if setting == nil {
				return nil
			}
			current := plain(ask.Values[ask.Key])
			var choices []tui.Choice
			for _, option := range setting.GetOptions() {
				choices = append(choices, tui.Choice{ID: option.GetValue(), Title: option.GetTitle(), Detail: option.GetDescription()})
			}
			return kit.PickAsked(hub, ask, ask.Title, ask.Intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
				everyday, advanced := options.Own(delegation.SettingsKey(choice.ID))
				if len(everyday)+len(advanced) == 0 {
					return picked(ask, quoted(choice.ID))
				}
				return hub.Push(d.methodPage(kit, hub, options, ask, choice, choice.ID == current, options.Version))
			})
		})
	}}
}

// Returns the page for a method with its own settings: whether the method is in use, its everyday settings, and its advanced settings.
// The page rebuilds its rows when the made count changes
func (d *desk) methodPage(kit *tui.Kit, hub *cards.Hub, options *configapp.Rows, ask tui.Ask, method tui.Choice, inUse bool,
	made func() uint64) *cards.List {
	key := delegation.SettingsKey(method.ID)
	var page *cards.List
	page = pageList(kit, pageSpec{
		title: method.Title,
		key:   "method:" + method.ID,
		intro: func() []string { return []string{cmp.Or(method.Detail, method.Title) + "."} },
		made:  made,
		rows: func() []pageRow {
			var rows []pageRow
			if inUse {
				rows = append(rows, pageRow{cells: []string{"In use", "", ""}, detail: []string{"Subagents run with this method."}})
			} else {
				rows = append(rows, pageRow{cells: []string{"Use", "", ""}, detail: []string{"Run subagents with this method."},
					hints: []wm.Hint{{Action: "hub.use", Label: "use"}},
					use: func(*cards.List) tea.Cmd {
						return tea.Batch(hub.Close(page), picked(ask, quoted(method.ID)))
					}})
			}
			everyday, _ := options.Own(key)
			rows = append(rows, optionRows(options, "Options", everyday...)...)
			cells, open, ok := options.OwnAdvanced(key)
			return append(rows, advancedRow(cells, open, ok, "Advanced "+method.Title+" settings.")...)
		},
	})
	options.Watch(page)
	return page
}
