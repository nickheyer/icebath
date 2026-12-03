package app

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"go.yaml.in/yaml/v3"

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

// How many settings the Advanced page of a provider holds: those few people change, and the limits by model
func (p *providers) rare(entry *providerv1.Provider) int {
	_, rare := p.options.Section(entry.GetSection())
	return len(rare) + 1
}

// What the rows of a page of a provider's limits were made of: the setting of the time limits by model, the look and the names of
// providers kept
type limitsKey struct {
	from  *configv1.Setting
	look  theme.ID
	names uint64
}

// Opens the Advanced page of a provider: its settings that few people change, as Settings draws them, then its time limits by model
func (p *providers) advanced(name string) tea.Cmd {
	t := p.kit.Env.Theme
	entry := p.find(name)
	if entry == nil {
		return nil
	}
	var rows []*configv1.Setting
	// Rows as last made and what they were made of, handed back as the very rows while none of it changed
	var cells [][]string
	var made limitsKey
	madeOK := false
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Advanced",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":advanced",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"Settings of " + entry.GetDisplayName() + " that few people change."} },
		Columns: pageColumns,
		Rows: func() [][]string {
			_, rare := p.options.Section(entry.GetSection())
			look := p.kit.Env.Theme
			key := limitsKey{from: p.options.Setting(entry.GetSection() + "." + providerconfig.ModelTimeouts), look: look.ID(), names: p.names.seen()}
			if madeOK && made == key && slices.Equal(rows, rare) {
				return cells
			}
			rows = rare
			cells = make([][]string, 0, len(rows)+1)
			for _, setting := range rows {
				cells = append(cells, p.options.Cells(setting))
			}
			cells = append(cells, []string{"Limits by model", render.Dim(look.Glyphs.Forward, look), render.Dim(timeoutsWords(p.timeouts(entry)), look)})
			made, madeOK = key, true
			return cells
		},
		Detail: func(i int) []string {
			if i >= 0 && i < len(rows) {
				return p.options.Detail(rows[i], false)
			}
			return []string{"Time limits for single models of " + entry.GetDisplayName() + "."}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(rows) {
				return p.options.Hints(rows[i])
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < len(rows) {
					return p.options.Change(rows[i])
				}
				return p.limitsByModel(name)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < len(rows) {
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

// Time limits by model of a provider as last decoded, and the setting they were decoded from, which a later read replaces
type decodedLimits struct {
	from  *configv1.Setting
	table map[string]map[string]any
	ok    bool
}

// Time limits of single models of the provider as kept, by model, decoded once for each value of the setting. The table is shared, so a
// caller that changes it copies it first
func (p *providers) timeouts(entry *providerv1.Provider) map[string]map[string]any {
	setting := p.options.Setting(entry.GetSection() + "." + providerconfig.ModelTimeouts)
	if p.limits.ok && p.limits.from == setting {
		return p.limits.table
	}
	var table map[string]map[string]any
	if setting != nil {
		yaml.Unmarshal([]byte(setting.GetValue()), &table)
	}
	p.limits = decodedLimits{from: setting, table: table, ok: true}
	return table
}

// The models with time limits of their own, in words
func timeoutsWords(table map[string]map[string]any) string {
	return strs.Count(len(table), "model")
}

// seconds returns a model's limit in words, or empty when it is unset.
func seconds(value any) string {
	n, _ := value.(int)
	if n <= 0 {
		return ""
	}
	return strs.Count(n, "second")
}

// Opens the time limits of single models of the provider: one row per model with its limits, then the row that adds one
func (p *providers) limitsByModel(name string) tea.Cmd {
	t := p.kit.Env.Theme
	entry := p.find(name)
	if entry == nil {
		return nil
	}
	var models []string
	// Rows as last made and what they were made of, handed back as the very rows while none of it changed
	var cells [][]string
	var made limitsKey
	madeOK := false
	list := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Limits by model",
		Glyph:   t.Glyphs.Models,
		Key:     "providers:" + name + ":timeouts",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{"Time limits for single models of " + entry.GetDisplayName() + "."} },
		Columns: pageColumns,
		Rows: func() [][]string {
			look := p.kit.Env.Theme
			key := limitsKey{from: p.options.Setting(entry.GetSection() + "." + providerconfig.ModelTimeouts), look: look.ID()}
			if madeOK && made == key {
				return cells
			}
			table := p.timeouts(entry)
			models = slices.Sorted(maps.Keys(table))
			cells = make([][]string, 0, len(models)+1)
			for _, model := range models {
				limits := table[model]
				var parts []string
				if text := seconds(limits[providerconfig.ModelRequestTimeout]); text != "" {
					parts = append(parts, text)
				}
				if text := seconds(limits[providerconfig.ModelStaleTimeout]); text != "" {
					parts = append(parts, "silence "+text)
				}
				cells = append(cells, []string{model, "", render.Dim(strings.Join(parts, " · "), look)})
			}
			cells = append(cells, []string{"Add a limit for a model", render.Dim(look.Glyphs.Forward, look), ""})
			made, madeOK = key, true
			return cells
		},
		Detail: func(i int) []string {
			if i < len(models) {
				return []string{"The time limits of " + models[i] + " over those of " + entry.GetDisplayName() + "."}
			}
			return []string{"Pick a model of " + entry.GetDisplayName() + " and give it time limits of its own."}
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
				if i < len(models) {
					return p.modelLimits(entry, models[i])
				}
				return p.addModelLimit(entry)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= len(models) {
					return nil
				}
				model := models[i]
				l.Confirm(cards.Question{Text: "Remove the time limits of " + model + "? It takes those of " + entry.GetDisplayName() + " again.",
					Verb: "Remove"}, func() tea.Cmd {
					return p.keepLimits(entry, model, nil, model+" takes the time limits of "+entry.GetDisplayName()+" again.")
				})
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return p.addModelLimit(entry) },
		},
	})
	list.ToggleDetail()
	list.Refresh()
	p.views.Add(list)
	p.options.Watch(list)
	return p.hub.Push(list)
}

// Fields of the time limits of one model, as typed numbers of seconds
func limitFields(limits map[string]any) []cards.Field {
	value := func(name string) string {
		if n, _ := limits[name].(int); n > 0 {
			return strconv.Itoa(n)
		}
		return ""
	}
	check := func(text string) string {
		if text = strings.TrimSpace(text); text == "" {
			return ""
		}
		if n, err := strconv.Atoi(text); err != nil || n < 0 {
			return "a whole number"
		}
		return ""
	}
	return []cards.Field{
		{ID: providerconfig.ModelRequestTimeout, Label: "Timeout", Value: value(providerconfig.ModelRequestTimeout), Check: check, Unit: "seconds",
			Help: "Longest one request to this model may take."},
		{ID: providerconfig.ModelStaleTimeout, Label: "Silence", Value: value(providerconfig.ModelStaleTimeout), Check: check, Unit: "seconds",
			Help: "Longest a reply of this model may stay silent."},
	}
}

// Picks a model of the provider, then asks its time limits; written once they are given
func (p *providers) addModelLimit(entry *providerv1.Provider) tea.Cmd {
	key := entry.GetSection() + "." + providerconfig.ModelTimeouts
	ask := tui.Ask{Title: "Add a limit for a model", Intro: []string{"Pick the model of " + entry.GetDisplayName() + " to give time limits of its own."},
		Key: key, Values: map[string]string{}, Profile: p.profile}
	ask.Done = func(values map[string]string) tea.Cmd {
		var model string
		yaml.Unmarshal([]byte(values[key]), &model)
		if model == "" {
			return nil
		}
		return p.modelLimits(entry, model)
	}
	cmd, _ := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
	return cmd
}

// Asks the time limits of one model of the provider and keeps them; none given removes them
func (p *providers) modelLimits(entry *providerv1.Provider, model string) tea.Cmd {
	j := newJob(p.kit, p.hub, model)
	return j.Ask("The time limits of "+model+" over those of "+entry.GetDisplayName()+".", limitFields(p.timeouts(entry)[model]), "Save",
		func(values map[string]string) tea.Cmd {
			limits := map[string]any{}
			for _, name := range []string{providerconfig.ModelRequestTimeout, providerconfig.ModelStaleTimeout} {
				if n, err := strconv.Atoi(strings.TrimSpace(values[name])); err == nil && n > 0 {
					limits[name] = n
				}
			}
			said := model + " takes the time limits of " + entry.GetDisplayName() + " again."
			if len(limits) > 0 {
				said = "Kept the time limits of " + model + "."
			}
			return tea.Batch(j.End(), p.keepLimits(entry, model, limits, said))
		})
}

// Keeps the time limits of one model of the provider, none taking them away, and says what came of it. A model named with a dot, as many
// are, can't be one part of a key, which is split on its dots, so the limits by model are written whole with that model among them
func (p *providers) keepLimits(entry *providerv1.Provider, model string, limits map[string]any, said string) tea.Cmd {
	key := entry.GetSection() + "." + providerconfig.ModelTimeouts
	var kept any
	if len(limits) > 0 {
		kept = limits
	}
	if strings.Contains(model, ".") {
		table := map[string]map[string]any{}
		maps.Copy(table, p.timeouts(entry))
		delete(table, model)
		if len(limits) > 0 {
			table[model] = limits
		}
		kept = nil
		if len(table) > 0 {
			kept = table
		}
	} else {
		key += "." + model
	}
	value := "null"
	if kept != nil {
		encoded, err := yaml.Marshal(kept)
		if err != nil {
			return p.hub.Fail(err.Error())
		}
		value = strings.TrimSpace(string(encoded))
	}
	return p.store(entry, key, value, said)
}
