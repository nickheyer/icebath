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

// Why a list of the provider could not be read, in words
func unread(err error) string {
	return strings.TrimSuffix(tui.Reason(err), ".") + "."
}

// What a page of a provider's models knows: what the provider lists and of each model, and why it gave no list of its own; with the
// readings asked for and answered so far, so an answer that comes after a later one is dropped and the rows are made again only once
// another answer came
type listing struct {
	listed   []string
	details  map[string]*providerv1.Model
	failed   error
	loaded   bool
	fallback bool
	unlisted string
	asked    int
	answered int
	read     int
}

// Rows of a page of a provider's models as last made, and what they were made of: the provider as read, the reading of its list and the
// look. The models in the order they show, then an empty name for the row that asks for one; those ticked; and the cells, the words a
// search reads and the lines under the list of each
type offered struct {
	ok     bool
	entry  *providerv1.Provider
	read   int
	look   theme.ID
	ids    []string
	ticked map[string]bool
	cells  [][]string
	words  []string
	lines  [][]string
	said   []bool
}

// Models of the provider the model list offers as its Models setting names them, never the mark of a hidden provider, which is no model
func chosen(entry *providerv1.Provider) []string {
	return slices.DeleteFunc(slices.Clone(entry.GetModels()), func(model string) bool { return model == providerconfig.NoModels })
}

// Models the provider lists, each ticked or not for the model list; with none ticked it offers every model listed. A provider whose own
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
			o.look, o.lines, o.said = look.ID(), make([][]string, len(o.ids)), make([]bool, len(o.ids))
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
		if refresh {
			p.hub.Busy("Asking " + current().GetDisplayName() + " for its models...")
		}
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
					l.listed, l.fallback, l.unlisted, l.details = response.GetModels(), response.GetFallback(), response.GetUnlisted(), details
				}
				l.read++
				list.Refresh()
				switch {
				case refresh && err == nil && l.unlisted != "" && len(l.listed) == 0:
					return p.hub.Fail(l.unlisted)
				case refresh && err == nil:
					return p.hub.Done("Read the models of " + current().GetDisplayName() + " again: " + strs.Count(len(l.listed), "model") + ".")
				case refresh:
					// Why the list could not be read stands above it
					p.hub.Quiet()
				}
				return nil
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
			return p.hub.Fail(err.Error())
		}
		p.hub.Busy("Saving...")
		return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
			return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: current().GetSection() + "." + providerconfig.Models,
				Value: string(value)})
		}, func(*configv1.SetResponse) tea.Cmd {
			done := "The model list offers " + model + "."
			switch {
			case !on && len(picked) == 0:
				done = "The model list offers every model of " + current().GetDisplayName() + " again."
			case !on:
				done = "The model list no longer offers " + model + "."
			}
			return tea.Batch(p.hub.Done(done), p.load(name), p.options.Load(nil))
		})
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Models offered",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":models",
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Bar:     true,
		Intro: func() []string {
			return []string{"The models of " + current().GetDisplayName() + " that the model list offers. While none is ticked, it offers them all."}
		},
		Columns: []render.Column{{}, {}, {}, {}, {Flex: 1}},
		// The very rows are handed back while they were not made again, which the list takes as rows that did not change
		Rows:  rows,
		Words: func(i int) string { return o.words[i] },
		Detail: func(i int) []string {
			if !o.said[i] {
				o.said[i] = true
				switch model := o.ids[i]; {
				case model == "":
					o.lines[i] = []string{"Type the name of a model that " + current().GetDisplayName() + " serves, as it names it."}
				default:
					o.lines[i] = describeModel(l.details[model], p.kit.Env.Theme)
				}
			}
			return o.lines[i]
		},
		Banner: func() string {
			look := p.kit.Env.Theme
			switch {
			case !l.loaded && len(o.ids) > 0:
				return render.Dim("Asking "+current().GetDisplayName()+" for its models...", look)
			case l.failed != nil:
				return render.Warm("The list could not be read: "+unread(l.failed), look)
			case l.fallback && l.unlisted != "":
				return render.Warm(l.unlisted+" These are the models icebath knows for it.", look)
			case l.fallback:
				return render.Warm(current().GetDisplayName()+" gave no list, so these are the models icebath knows for it.", look)
			case l.unlisted != "":
				return render.Warm(l.unlisted, look)
			case l.loaded && len(l.listed) == 0:
				return render.Warm(current().GetDisplayName()+" lists no model.", look)
			}
			return ""
		},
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
				field := cards.Field{Label: "Model", Help: "The name of a model that " + current().GetDisplayName() + " serves."}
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

// What is known of a model: how much it reads and writes at once, its prices and what it can do
func describeModel(detail *providerv1.Model, t theme.Theme) []string {
	if detail == nil {
		return nil
	}
	var lines []string
	if detail.GetContext() > 0 {
		lines = append(lines, "Reads up to "+strs.Thousands(detail.GetContext())+" tokens at once.")
	}
	if detail.GetMaxOutput() > 0 {
		lines = append(lines, "Writes up to "+strs.Thousands(detail.GetMaxOutput())+" tokens in one reply.")
	}
	if said := prices(detail); said != "" {
		line := "Price for a million tokens: " + said
		if cache := models.PerMillion(detail.GetCacheReadPrice()); cache != "" {
			line += ", " + cache + " read from the cache"
		}
		lines = append(lines, line+".")
	}
	if detail.GetAbilities() != "" {
		lines = append(lines, "Can do: "+detail.GetAbilities()+".")
	}
	switch {
	case detail.GetMandatoryReasoning():
		lines = append(lines, render.Dim("It always reasons before it answers.", t))
	case detail.Reasoning != nil && !detail.GetReasoning():
		lines = append(lines, render.Dim("It takes no reasoning effort.", t))
	case len(detail.GetEfforts()) > 0:
		lines = append(lines, render.Dim("Reasoning efforts: "+strings.Join(detail.GetEfforts(), ", ")+".", t))
	}
	if detail.GetNote() != "" {
		lines = append(lines, render.Dim("Marked "+detail.GetNote()+".", t))
	}
	return lines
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

// When a usage window starts over, in words
func resetWords(at time.Time) string {
	if time.Until(at) <= time.Minute {
		return "Starts over soon"
	}
	return "Starts over " + left(at) + ", " + provider.Clock(at)
}

// What the provider says the account in use may still spend, read now, each window a row with its bar and when it starts over. ctrl+r
// reads it again
func (p *providers) usage(name string) tea.Cmd {
	t := p.kit.Env.Theme
	entry := p.find(name)
	if entry == nil {
		return nil
	}
	var reading *providerv1.AccountUsage
	var failed error
	loaded := false
	// Readings asked for and answered so far, so an answer that comes after a later one is dropped
	asked, answered := 0, 0
	var list *cards.List
	shown := entry.GetDisplayName()
	read := func(again bool) tea.Cmd {
		if again {
			p.hub.Busy("Asking " + shown + " what the account may still spend...")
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
				// What was read, or why it could not be, takes the place of the rows
				if again {
					p.hub.Quiet()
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
		Intro: func() []string {
			lines := []string{"What " + shown + " says the account in use may still spend."}
			if plan := reading.GetPlan(); plan != "" {
				lines = append(lines, "Plan: "+plan)
			}
			return append(lines, reading.GetDetails()...)
		},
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
				lines = append(lines, "A limit on one family of models, not on the whole account.")
			}
			if window.Used != nil {
				lines = append(lines, strconv.Itoa(int(100-min(max(window.GetUsed(), 0), 100)))+"% is left.")
			}
			if fetched := reading.GetFetched(); fetched != nil {
				lines = append(lines, render.Dim("Read at "+provider.Clock(fetched.AsTime()), t))
			}
			return lines
		},
		Banner: func() string {
			if why := reading.GetUnavailable(); why != "" {
				return render.Warm(shown+" can't say what this account may spend: "+strings.TrimSuffix(why, ".")+".", t)
			}
			return ""
		},
		Empty: func() string {
			switch {
			case failed != nil:
				return unread(failed)
			case !loaded:
				return cards.Loading
			case reading.GetUnavailable() != "":
				return ""
			}
			return shown + " said nothing of the limits of this account. " + p.kit.Env.Keys.Display("hub.refresh") + " asks again."
		},
		Free:    map[string]bool{"hub.refresh": true},
		Hints:   func(*cards.List, int) []wm.Hint { return []wm.Hint{{Action: "hub.refresh", Label: "refresh"}} },
		Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.refresh": func(*cards.List, int) tea.Cmd { return read(true) }},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), read(false))
}
