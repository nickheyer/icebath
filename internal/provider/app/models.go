package app

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

	"github.com/nickheyer/icebath/v2/internal/models"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Cells of the bar of a usage window
const usageBar = 10

// What a page of a provider's models knows: what the provider lists and of each model, and why it gave no list of its own. With the
// readings asked for and answered so far, so an answer that comes after a later one is dropped and the rows are made again only once
// another answer came
type listing struct {
	listed   []string
	details  map[string]*providerv1.Model
	failed   error
	loaded   bool
	unlisted string
	asked    int
	answered int
	read     int
}

// offered has the last made rows for a provider's models page and their sources: the read provider, the list reading and the look. ids has
// the models in their order, then an empty name for the row that asks for one, ticked has the ticked models, and cells and words have each
// row's cells and the words a search reads.
type offered struct {
	ok     bool
	entry  *providerv1.Provider
	read   int
	look   theme.ID
	ids    []string
	ticked map[string]bool
	cells  [][]string
	words  []string
}

// Models of the provider the model list offers as its Models setting names them, never the mark of a hidden provider, which is no model
func chosen(entry *providerv1.Provider) []string {
	return slices.DeleteFunc(slices.Clone(entry.GetModels()), func(model string) bool { return model == providerconfig.NoModels })
}

// Models the provider lists, each ticked or not for the model list. With none ticked it offers every model listed. A provider whose own
// list is missing takes a model name typed on purpose. ctrl+r reads the list from the provider again
func (p *providers) models(name string) tea.Cmd {
	t := p.kit.Env.Theme
	if p.find(name) == nil {
		return nil
	}
	gone := &providerv1.Provider{Name: name}
	current := func() *providerv1.Provider {
		if entry := p.find(name); entry != nil {
			return entry
		}
		return gone
	}
	l := &listing{details: map[string]*providerv1.Model{}}
	var o offered
	// Rows made again only once the provider or the reading of its list changed, and their cells again for another look: the models in
	// the order they show, then the row that asks for a name while the provider's own list is missing or names no model
	rows := func() [][]string {
		entry, look := current(), p.kit.Env.Theme
		if !o.ok || o.entry != entry || o.read != l.read {
			ids := chosen(entry)
			ticked := make(map[string]bool, len(ids))
			for _, id := range ids {
				ticked[id] = true
			}
			seen := maps.Clone(ticked)
			for _, model := range l.listed {
				if !seen[model] {
					seen[model] = true
					ids = append(ids, model)
				}
			}
			if l.loaded && (l.failed != nil || l.unlisted != "" || len(ids) == 0) {
				ids = append(ids, "")
			}
			words := make([]string, len(ids))
			for i, model := range ids {
				words[i] = l.details[model].GetAbilities() + " " + l.details[model].GetNote()
			}
			o = offered{ok: true, entry: entry, read: l.read, ids: ids, ticked: ticked, words: words}
		}
		if o.cells == nil || o.look != look.ID() {
			o.look = look.ID()
			o.cells = make([][]string, len(o.ids))
			for i, model := range o.ids {
				if model == "" {
					o.cells[i] = []string{"", render.Dim("Other model", look), "", "", ""}
					continue
				}
				box := "[ ]"
				if o.ticked[model] {
					box = "[x]"
				}
				detail := l.details[model]
				window := ""
				if detail.GetContext() > 0 {
					window = models.Tokens(detail.GetContext()) + " context"
				}
				o.cells[i] = []string{box, model, render.Dim(window, look), render.Dim(prices(detail), look), render.Dim(detail.GetNote(), look)}
			}
		}
		return o.cells
	}
	var list *cards.List
	read := func(refresh bool) tea.Cmd {
		note := p.hub.Busy("Fetching the models...")
		l.asked++
		asked := l.asked
		return tui.Async(func() func() tea.Cmd {
			response, err := p.service.Models(p.kit.Env.Ctx, &providerv1.ModelsRequest{Profile: p.profile, Provider: name, Refresh: refresh})
			details := make(map[string]*providerv1.Model, len(response.GetDetails()))
			for _, detail := range response.GetDetails() {
				details[detail.GetId()] = detail
			}
			return func() tea.Cmd {
				// The answer of a later reading came first, and is the newer one
				if asked < l.answered {
					return nil
				}
				l.answered = asked
				l.failed, l.loaded = err, true
				if err == nil {
					l.listed, l.unlisted, l.details = response.GetModels(), response.GetUnlisted(), details
				}
				l.read++
				list.Refresh()
				p.hub.Over(note)
				var reload tea.Cmd
				if err == nil && len(l.listed) > 0 {
					if standard := current().GetDefaultModel(); standard == "" || !slices.Contains(l.listed, standard) {
						reload = p.load(name)
					}
				}
				switch {
				case err != nil:
					return tea.Batch(reload, p.hub.Fail("Couldn't load the model list. "+strs.Full(tui.Reason(err))))
				case refresh:
					return tea.Batch(reload, p.hub.Done("Fetched "+strs.Count(len(l.listed), "model")+"."))
				}
				return reload
			}
		})
	}
	tick := func(model string, on bool) tea.Cmd {
		picked := chosen(current())
		if on && !slices.Contains(picked, model) {
			picked = append(picked, model)
		} else if !on {
			picked = slices.DeleteFunc(picked, func(have string) bool { return have == model })
		}
		value, err := yaml.Marshal(picked)
		if err != nil {
			return p.hub.Fail(tui.Reason(err))
		}
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
			return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: current().GetSection() + "." + providerconfig.Models,
				Value: string(value)})
		}, func(*configv1.SetResponse) tea.Cmd {
			done := "The model list offers " + model + "."
			switch {
			case !on && len(picked) == 0:
				done = "The model list offers every " + current().GetDisplayName() + " model again."
			case !on:
				done = "The model list no longer offers " + model + "."
			}
			return tea.Batch(p.hub.Done(done), p.load(name), p.options.Load(nil))
		})
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Models",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":models",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro: func() []string {
			return []string{"Select the models to show in the model list. Leave all unchecked to show them all."}
		},
		Columns: []render.Column{{}, {}, {}, {}, {Flex: 1}},
		// The very rows are handed back while they were not made again, which the list takes as rows that did not change
		Rows:  rows,
		Words: func(i int) string { return o.words[i] },
		Facts: func(i int) []render.Fact {
			if model := o.ids[i]; model != "" {
				return modelFacts(l.details[model])
			}
			return nil
		},
		// The reading shows in the foot, and a failed one in a toast
		Empty: func() string { return tui.Waiting(l.loaded, nil, "") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0 || i >= len(o.ids):
				return []wm.Hint{{Action: "hub.refresh", Label: "refresh"}}
			case o.ids[i] == "":
				return []wm.Hint{{Action: "hub.use", Label: "type"}, {Action: "hub.refresh", Label: "refresh"}}
			case o.ticked[o.ids[i]]:
				return []wm.Hint{{Action: "hub.use", Label: "untick"}, {Action: "hub.refresh", Label: "refresh"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "tick"}, {Action: "hub.refresh", Label: "refresh"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if model := o.ids[i]; model != "" {
					return tick(model, !o.ticked[model])
				}
				field := cards.Field{Label: "Model", Help: "Enter the exact model ID used by " + current().GetDisplayName() + "."}
				return p.kit.Ask(p.hub, "Other model", field, "Add", func(typed string) tea.Cmd { return tick(typed, true) })
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return read(true) },
		},
	})
	list.ToggleDetail()
	p.views.Add(list)
	return tea.Batch(p.hub.Push(list), read(false))
}

// Prices of a model's input and output for a million tokens, empty when not known
func prices(detail *providerv1.Model) string {
	var parts []string
	if said := models.PerMillion(detail.GetInputPrice()); said != "" {
		parts = append(parts, said+" in")
	}
	if said := models.PerMillion(detail.GetOutputPrice()); said != "" {
		parts = append(parts, said+" out")
	}
	return strings.Join(parts, " · ")
}

// modelFacts returns a model's labeled values as far as they are known, the same on every screen that shows a model: its context and
// maximum output, its prices per million tokens, its abilities, its reasoning efforts, and its note.
func modelFacts(detail *providerv1.Model) []render.Fact {
	if detail == nil {
		return nil
	}
	context, reply := "", ""
	if n := detail.GetContext(); n > 0 {
		context = strs.Thousands(n) + " tokens"
	}
	if n := detail.GetMaxOutput(); n > 0 {
		reply = strs.Thousands(n) + " tokens"
	}
	var costs []string
	for _, price := range [][2]string{{detail.GetInputPrice(), " input"}, {detail.GetOutputPrice(), " output"},
		{detail.GetCacheReadPrice(), " cached input"}} {
		if said := models.PerMillion(price[0]); said != "" {
			costs = append(costs, said+price[1])
		}
	}
	reasoning := ""
	switch {
	case detail.GetMandatoryReasoning():
		reasoning = "Always on"
	case detail.Reasoning != nil && !detail.GetReasoning():
		reasoning = "Unsupported"
	case len(detail.GetEfforts()) > 0:
		efforts := make([]string, len(detail.GetEfforts()))
		for i, effort := range detail.GetEfforts() {
			efforts[i] = provider.EffortTitle(effort)
		}
		reasoning = strings.Join(efforts, ", ")
	}
	return []render.Fact{{Label: "Context", Value: context}, {Label: "Max output", Value: reply},
		{Label: "Per million tokens", Value: strings.Join(costs, ", ")}, {Label: "Abilities", Value: strings.TrimSpace(detail.GetAbilities())},
		{Label: "Reasoning", Value: reasoning}, {Label: "Note", Value: detail.GetNote()}}
}

// First window of a reading as a few words: its name, its bar and its share used
func glance(reading *providerv1.AccountUsage) string {
	for _, window := range reading.GetWindows() {
		if window.Used != nil {
			used := min(max(window.GetUsed(), 0), 100) / 100
			return window.GetLabel() + " " + provider.Bar(used, usageBar) + " " + provider.PercentUsed(used) + " used"
		}
	}
	return ""
}

// resetWords returns when a usage window resets, in words.
func resetWords(at time.Time) string {
	if time.Until(at) <= time.Minute {
		return "Resets soon"
	}
	return "Resets " + left(at) + " (" + provider.Clock(at) + ")"
}

// usage opens the usage page for the provider's account in use: one row per usage window with its bar and reset time. ctrl+r fetches the
// usage again.
func (p *providers) usage(name string) tea.Cmd {
	t := p.kit.Env.Theme
	if p.find(name) == nil {
		return nil
	}
	var reading *providerv1.AccountUsage
	var failed error
	loaded := false
	// Readings asked for and answered so far, so an answer that comes after a later one is dropped
	asked, answered := 0, 0
	var list *cards.List
	read := func(again bool) tea.Cmd {
		note := 0
		if again {
			note = p.hub.Busy("Fetching the usage...")
		}
		asked++
		at := asked
		return tui.Async(func() func() tea.Cmd {
			response, err := p.service.Usage(p.kit.Env.Ctx, &providerv1.UsageRequest{Profile: p.profile, Provider: name})
			return func() tea.Cmd {
				// The answer of a later reading came first, and is the newer one
				if at < answered {
					return nil
				}
				answered = at
				failed, loaded, reading = err, true, response.GetUsage()
				list.Refresh()
				if again {
					p.hub.Over(note)
				}
				if err != nil {
					return p.hub.Fail("The usage could not be fetched. " + strs.Full(tui.Reason(err)))
				}
				return nil
			}
		})
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Usage",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":usage",
		Context: cards.HubContext,
		// The plan shows in the frame's trailer and the provider's notes under each window, so no row moves when the usage is fetched again
		Status:  func() string { return reading.GetPlan() },
		Columns: []render.Column{{}, {}, {}, {Flex: 1}},
		Rows: func() [][]string {
			rows := make([][]string, len(reading.GetWindows()))
			for i, window := range reading.GetWindows() {
				bar, share := "", ""
				if window.Used != nil {
					used := min(max(window.GetUsed(), 0), 100) / 100
					bar, share = provider.Bar(used, usageBar), provider.PercentUsed(used)+" used"
				}
				when := window.GetDetail()
				if resets := window.GetResets(); resets != nil {
					when = resetWords(resets.AsTime())
				}
				rows[i] = []string{window.GetLabel(), bar, share, render.Dim(when, t)}
			}
			return rows
		},
		Detail: func(i int) []string {
			window := reading.GetWindows()[i]
			var lines []string
			if window.GetModel() {
				lines = append(lines, "This limit applies only to one model family.")
			}
			if window.Used != nil {
				lines = append(lines, strconv.Itoa(int(100-min(max(window.GetUsed(), 0), 100)))+"% left.")
			}
			lines = append(lines, reading.GetDetails()...)
			if fetched := reading.GetFetched(); fetched != nil {
				lines = append(lines, render.Dim("As of "+provider.Clock(fetched.AsTime()), t))
			}
			return lines
		},
		Empty:   func() string { return tui.Waiting(loaded, failed, "No limits yet.") },
		Free:    map[string]bool{"hub.refresh": true},
		Hints:   func(*cards.List, int) []wm.Hint { return []wm.Hint{{Action: "hub.refresh", Label: "refresh"}} },
		Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.refresh": func(*cards.List, int) tea.Cmd { return read(true) }},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), read(false))
}
