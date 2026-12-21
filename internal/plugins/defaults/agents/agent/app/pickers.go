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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// modelAt resolves the provider, model, and raw setting text associated with a setting key.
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

// modelDetail fetches model metadata from the provider, using defaults when name or model is empty.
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

// effortChoices returns available reasoning effort choices for detail.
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

// chooseEffort opens a reasoning effort picker for the specified model.
func (d *desk) chooseEffort(kit *tui.Kit, hub *cards.Hub, ask tui.Ask, name, model, shown string, current string,
	done func(effort string) tea.Cmd) tea.Cmd {
	lookingUp(hub)
	return tui.Async(func() func() tea.Cmd {
		detail := d.modelDetail(kit.Env.Ctx, ask.Profile, name, model)
		return func() tea.Cmd {
			lookedUp(hub)
			// Sanitize model name from session state.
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

// pickOwn opens a picker for a session-overridable setting, clearing the override when empty.
func pickOwn(kit *tui.Kit, hub *cards.Hub, title string, intro []string, choices []tui.Choice, inForce string, own bool,
	done func(id string) tea.Cmd) tea.Cmd {
	var ask tui.Ask
	if own {
		ask.Empty = func() tea.Cmd { return done("") }
	}
	return kit.PickAsked(hub, ask, title, intro, "choose", choices, inForce, func(choice tui.Choice) tea.Cmd { return done(choice.ID) })
}

// lookingUp displays a busy indicator while fetching model reasoning capabilities.
func lookingUp(hub *cards.Hub) {
	if hub != nil {
		hub.Busy("Loading reasoning options...")
	}
}

// lookedUp clears the busy indicator if still active.
func lookedUp(hub *cards.Hub) {
	if hub != nil && hub.Waiting() {
		hub.Quiet()
	}
}

// effortPicker returns the settings picker for reasoning effort settings. The efforts come from the server's list for the setting,
// the one every client is given, so the choices never differ between clients.
func (d *desk) effortPicker() tui.Picker {
	return tui.Picker{Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		lookingUp(hub)
		return tui.Async(func() func() tea.Cmd {
			_, _, shown := d.modelAt(kit.Env.Ctx, ask.Profile, ask.Key)
			listed, err := d.settings.Options(kit.Env.Ctx, &configv1.OptionsRequest{Profile: ask.Profile, Key: ask.Key})
			// Compare against the raw setting value so variable references like ${NAME} stay unmarked.
			current := plain(ask.Values[ask.Key])
			return func() tea.Cmd {
				lookedUp(hub)
				intro := []string{"How hard the model thinks before it answers."}
				if shown := safeLine(shown); shown != "" {
					intro = []string{"How hard " + shown + " thinks before it answers."}
				}
				if err != nil {
					intro = append(intro, lang.Reason(err))
				} else if note := safeLine(listed.GetNote()); note != "" {
					intro = append(intro, note)
				}
				var choices []tui.Choice
				for _, option := range listed.GetOptions() {
					choices = append(choices, tui.Choice{ID: option.GetValue(), Title: safeLine(option.GetTitle()),
						Detail: safeLine(option.GetDescription())})
				}
				return kit.PickAsked(hub, ask, "Reasoning effort", intro, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
					return picked(ask, quoted(choice.ID))
				})
			}
		})
	}}
}

// picked delivers the selected setting value to the ask callback.
func picked(ask tui.Ask, value string) tea.Cmd {
	return ask.Done(map[string]string{ask.Key: value})
}

// providerNames maps provider IDs to display names for the profile.
func (d *desk) providerNames(ctx context.Context, profile string) map[string]string {
	names := map[string]string{}
	if listed, err := d.providers.List(ctx, &providerv1.ListRequest{Profile: profile}); err == nil {
		for _, entry := range listed.GetProviders() {
			names[entry.GetName()] = entry.GetDisplayName()
		}
	}
	return names
}

// methodPicker returns the picker for subagent execution backends.
func (d *desk) methodPicker() tui.Picker {
	return tui.Picker{Open: func(kit *tui.Kit, hub *cards.Hub, ask tui.Ask) tea.Cmd {
		options := configapp.NewRows(kit, hub, d.settings, ask.Profile)
		if hub != nil {
			hub.Busy("Loading methods...")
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

// methodPage builds the configuration subpage for a subagent execution backend.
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
