package app

import (
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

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

// rare returns the row count for a provider's Advanced page (rare settings plus Model timeouts).
func (p *providers) rare(entry *providerv1.Provider) int {
	_, rare := p.options.Section(entry.GetSection())
	return len(rare) + 1
}

// limitsKey caches rendered row inputs for the provider's Advanced and Model timeouts pages.
type limitsKey struct {
	entry *providerv1.Provider
	look  theme.ID
	names uint64
}

// advanced opens a provider's Advanced page showing rarely changed settings and the Model timeouts row.
func (p *providers) advanced(name string) tea.Cmd {
	t := p.kit.Env.Theme
	current := func() *providerv1.Provider { return p.find(name) }
	if current() == nil {
		return nil
	}
	var rows []*configv1.Setting
	// Cached cells and inputs to avoid redundant rebuilds while unchanged.
	var cells [][]string
	var made limitsKey
	madeOK := false
	var list *cards.List
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Advanced",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":advanced",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: pageColumns,
		Rows: func() [][]string {
			entry := current()
			if entry == nil {
				rows, cells, madeOK = nil, nil, false
				return nil
			}
			_, rare := p.options.Section(entry.GetSection())
			look := p.kit.Env.Theme
			key := limitsKey{entry: entry, look: look.ID(), names: p.names.seen()}
			if madeOK && made == key && slices.Equal(rows, rare) {
				return cells
			}
			rows = rare
			cells = make([][]string, 0, len(rows)+1)
			for _, setting := range rows {
				cells = append(cells, p.options.Cells(setting))
			}
			cells = append(cells, []string{"Model timeouts", render.Dim(look.Glyphs.Forward, look), render.Dim(timeoutsWords(entry.GetModelTimeouts()), look)})
			made, madeOK = key, true
			return cells
		},
		Detail: func(i int) []string {
			if i >= 0 && i < len(rows) {
				return p.options.Detail(rows[i])
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if i >= 0 && i < len(rows) {
				return p.options.Facts(rows[i])
			}
			return nil
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(rows) {
				return p.options.Hints(rows[i])
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				entry := current()
				if entry == nil {
					return nil
				}
				if i < len(rows) {
					// Route base_url changes through the provider service so origin-bound key prompts run.
					if rows[i].GetKey() == entry.GetSection()+"."+providerconfig.BaseURL {
						return p.address(l, entry)
					}
					return p.options.Change(rows[i])
				}
				return p.limitsByModel(name)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				entry := current()
				if entry == nil {
					return nil
				}
				if i < len(rows) {
					if rows[i].GetKey() == entry.GetSection()+"."+providerconfig.BaseURL {
						return p.unaddress(l, entry)
					}
					return p.options.Reset(l, rows[i])
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	list.Refresh()
	p.views.Add(list)
	p.options.Watch(list)
	return p.hub.Push(list)
}

// timeoutsWords formats the count of models with custom timeouts.
func timeoutsWords(table map[string]*providerv1.ModelTimeout) string {
	return strs.Count(len(table), "model")
}

// wholeSeconds bounds the whole second counts written as integers, below the largest an int holds.
const wholeSeconds = 1e15

// seconds formats a timeout duration in seconds, or empty if unset.
func seconds(value float64) string {
	if value <= 0 {
		return ""
	}
	if math.Trunc(value) == value && value < wholeSeconds {
		return strs.Count(int(value), "second")
	}
	return strconv.FormatFloat(value, 'f', -1, 64) + " seconds"
}

// limitsByModel opens the provider's Model timeouts page.
func (p *providers) limitsByModel(name string) tea.Cmd {
	t := p.kit.Env.Theme
	current := func() *providerv1.Provider { return p.find(name) }
	if current() == nil {
		return nil
	}
	var models []string
	// Cached cells and inputs to avoid redundant rebuilds while unchanged.
	var cells [][]string
	var made limitsKey
	madeOK := false
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Model timeouts",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":timeouts",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: pageColumns,
		Rows: func() [][]string {
			entry := current()
			if entry == nil {
				models, cells, madeOK = nil, nil, false
				return nil
			}
			look := p.kit.Env.Theme
			key := limitsKey{entry: entry, look: look.ID()}
			if madeOK && made == key {
				return cells
			}
			table := entry.GetModelTimeouts()
			models = slices.Sorted(maps.Keys(table))
			cells = make([][]string, 0, len(models)+1)
			for _, model := range models {
				limits := table[model]
				var parts []string
				if text := seconds(limits.GetTimeoutSeconds()); text != "" {
					parts = append(parts, "Timeout "+text)
				}
				if text := seconds(limits.GetStaleTimeoutSeconds()); text != "" {
					parts = append(parts, "Idle timeout "+text)
				}
				cells = append(cells, []string{model, "", render.Dim(strings.Join(parts, " · "), look)})
			}
			cells = append(cells, []string{"Add a model timeout", render.Dim(look.Glyphs.Forward, look), ""})
			made, madeOK = key, true
			return cells
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(models) {
				return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "add"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				entry := current()
				if entry == nil {
					return nil
				}
				if i < len(models) {
					return p.modelLimits(entry, models[i])
				}
				return p.addModelLimit(entry)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				entry := current()
				if entry == nil || i >= len(models) {
					return nil
				}
				model := models[i]
				l.Confirm(cards.Question{Text: "Remove timeouts for " + model + "? It will use " + entry.GetDisplayName() + " default timeouts.",
					Verb: "Remove"}, func() tea.Cmd {
					return p.keepLimits(entry, model, nil, model+" now uses "+entry.GetDisplayName()+" default timeouts.")
				})
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd {
				if entry := current(); entry != nil {
					return p.addModelLimit(entry)
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	list.Refresh()
	p.views.Add(list)
	p.options.Watch(list)
	return p.hub.Push(list)
}

// limitFields returns the form fields for one model's timeouts in seconds. provider is the provider's display name.
func limitFields(provider string, limit *providerv1.ModelTimeout) []cards.Field {
	value := func(n float64) string {
		if n <= 0 {
			return ""
		}
		if math.Trunc(n) == n && n < wholeSeconds {
			return strconv.Itoa(int(n))
		}
		return strconv.FormatFloat(n, 'f', -1, 64)
	}
	// Zero leaves the timeout unset like an empty field, and a timeout itself is at least the second the setting declares.
	check := func(text string) string {
		if text = strings.TrimSpace(text); text == "" {
			return ""
		}
		if n, err := strconv.ParseFloat(text, 64); err != nil || math.IsNaN(n) || math.IsInf(n, 0) || n < 0 || n > 0 && n < 1 {
			return "1 or more seconds"
		}
		return ""
	}
	return []cards.Field{
		{ID: providerconfig.ModelRequestTimeout, Label: "Timeout", Value: value(limit.GetTimeoutSeconds()), Check: check, Unit: "seconds",
			Help: "Time limit per request. Leave empty to use the " + provider + " timeout."},
		{ID: providerconfig.ModelStaleTimeout, Label: "Idle timeout", Value: value(limit.GetStaleTimeoutSeconds()), Check: check, Unit: "seconds",
			Help: "Time limit for a pause in a reply. Leave empty to use the " + provider + " idle timeout."},
	}
}

// addModelLimit picks one of the provider's models, then asks for its timeouts. They are saved when the form is sent.
func (p *providers) addModelLimit(entry *providerv1.Provider) tea.Cmd {
	key := entry.GetSection() + "." + providerconfig.ModelTimeouts
	ask := tui.Ask{Title: "Add a model timeout", Key: key, Values: map[string]string{}, Profile: p.profile}
	ask.Done = func(values map[string]string) tea.Cmd {
		model := decode(values[key])
		if model == "" {
			return nil
		}
		return p.modelLimits(entry, model)
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// modelLimits asks for one model's timeouts and saves them. Leaving both fields empty removes them.
func (p *providers) modelLimits(entry *providerv1.Provider, model string) tea.Cmd {
	j := newJob(p.kit, p.hub, model)
	return j.Ask("", limitFields(entry.GetDisplayName(), entry.GetModelTimeouts()[model]), "Save",
		func(values map[string]string) tea.Cmd {
			var timeout providerv1.ModelTimeout
			if n, err := strconv.ParseFloat(strings.TrimSpace(values[providerconfig.ModelRequestTimeout]), 64); err == nil && n > 0 {
				timeout.TimeoutSeconds = n
			}
			if n, err := strconv.ParseFloat(strings.TrimSpace(values[providerconfig.ModelStaleTimeout]), 64); err == nil && n > 0 {
				timeout.StaleTimeoutSeconds = n
			}
			var kept *providerv1.ModelTimeout
			said := model + " now uses " + entry.GetDisplayName() + " default timeouts."
			if timeout.TimeoutSeconds > 0 || timeout.StaleTimeoutSeconds > 0 {
				kept = &timeout
				said = "Saved timeouts for " + model + "."
			}
			return tea.Batch(j.End(), p.keepLimits(entry, model, kept, said))
		})
}

// keepLimits writes or clears per-model timeouts for model through ProviderService and shows said on success.
func (p *providers) keepLimits(entry *providerv1.Provider, model string, timeout *providerv1.ModelTimeout, said string) tea.Cmd {
	p.hub.Busy("Saving...")
	if timeout == nil || (timeout.GetTimeoutSeconds() <= 0 && timeout.GetStaleTimeoutSeconds() <= 0) {
		return tui.Call(p.hub, func() (*providerv1.RemoveModelTimeoutsResponse, error) {
			return p.service.RemoveModelTimeouts(p.kit.Env.Ctx, &providerv1.RemoveModelTimeoutsRequest{
				Profile:  p.profile,
				Provider: entry.GetName(),
				Model:    model,
			})
		}, func(*providerv1.RemoveModelTimeoutsResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(said), p.load(entry.GetName()), p.options.Load(nil))
		})
	}
	return tui.Call(p.hub, func() (*providerv1.SetModelTimeoutsResponse, error) {
		return p.service.SetModelTimeouts(p.kit.Env.Ctx, &providerv1.SetModelTimeoutsRequest{
			Profile:  p.profile,
			Provider: entry.GetName(),
			Model:    model,
			Timeout:  timeout,
		})
	}, func(*providerv1.SetModelTimeoutsResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(said), p.load(entry.GetName()), p.options.Load(nil))
	})
}
