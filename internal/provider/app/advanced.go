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
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// rare counts the rows on a provider's Advanced page: its rarely changed settings plus the Model timeouts row
func (p *providers) rare(entry *providerv1.Provider) int {
	_, rare := p.options.Section(entry.GetSection())
	return len(rare) + 1
}

// limitsKey records the inputs that built the rows on a provider limits page: the Model timeouts setting, the theme and the count
// of provider name listings kept so far
type limitsKey struct {
	from  *configv1.Setting
	look  theme.ID
	names uint64
}

// advanced opens a provider's Advanced page: its rarely changed settings in the Settings layout, then the Model timeouts row.
func (p *providers) advanced(name string) tea.Cmd {
	t := p.kit.Env.Theme
	entry := p.find(name)
	if entry == nil {
		return nil
	}
	var rows []*configv1.Setting
	// Rows returns the last built cells again while the inputs recorded in made stay the same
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
			cells = append(cells, []string{"Model timeouts", render.Dim(look.Glyphs.Forward, look), render.Dim(timeoutsWords(p.timeouts(entry)), look)})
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
				if i < len(rows) {
					// The address goes through the provider service, which asks for the key of an address on another origin
					if rows[i].GetKey() == entry.GetSection()+"."+providerconfig.BaseURL {
						if current := p.find(name); current != nil {
							return p.address(l, current)
						}
						return nil
					}
					return p.options.Change(rows[i])
				}
				return p.limitsByModel(name)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < len(rows) {
					if rows[i].GetKey() == entry.GetSection()+"."+providerconfig.BaseURL {
						if current := p.find(name); current != nil {
							return p.unaddress(l, current)
						}
						return nil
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

// decodedLimits caches the per-model time limits for a provider, decoded from the setting in from. A read that finds a different
// setting decodes the limits again and replaces the cache
type decodedLimits struct {
	from  *configv1.Setting
	table map[string]map[string]any
	ok    bool
}

// timeouts returns the stored per-model time limits for the provider, keyed by model and decoded once per setting value. The table is
// shared, so a caller that changes it copies it first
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

// timeoutsWords returns in words how many models have their own time limits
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

// limitsByModel opens the provider's Model timeouts page: one row per model with its timeouts, then the row that adds a model.
func (p *providers) limitsByModel(name string) tea.Cmd {
	t := p.kit.Env.Theme
	entry := p.find(name)
	if entry == nil {
		return nil
	}
	var models []string
	// Rows returns the last built cells again while the inputs recorded in made stay the same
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
					parts = append(parts, "Timeout "+text)
				}
				if text := seconds(limits[providerconfig.ModelStaleTimeout]); text != "" {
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
				l.Confirm(cards.Question{Text: "Remove the timeouts for " + model + "? It uses the " + entry.GetDisplayName() + " timeouts again.",
					Verb: "Remove"}, func() tea.Cmd {
					return p.keepLimits(entry, model, nil, model+" uses the "+entry.GetDisplayName()+" timeouts again.")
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

// limitFields returns the form fields for one model's timeouts, typed as whole seconds. provider is the provider's display name.
func limitFields(provider string, limits map[string]any) []cards.Field {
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
			Help: "Time limit per request. Leave empty to use the " + provider + " timeout."},
		{ID: providerconfig.ModelStaleTimeout, Label: "Idle timeout", Value: value(providerconfig.ModelStaleTimeout), Check: check, Unit: "seconds",
			Help: "Time limit for a pause in a reply. Leave empty to use the " + provider + " idle timeout."},
	}
}

// addModelLimit picks one of the provider's models, then asks for its timeouts. They are saved when the form is sent.
func (p *providers) addModelLimit(entry *providerv1.Provider) tea.Cmd {
	key := entry.GetSection() + "." + providerconfig.ModelTimeouts
	ask := tui.Ask{Title: "Add a model timeout", Key: key, Values: map[string]string{}, Profile: p.profile}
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

// modelLimits asks for one model's timeouts and saves them. Leaving both fields empty removes them.
func (p *providers) modelLimits(entry *providerv1.Provider, model string) tea.Cmd {
	j := newJob(p.kit, p.hub, model)
	return j.Ask("", limitFields(entry.GetDisplayName(), p.timeouts(entry)[model]), "Save",
		func(values map[string]string) tea.Cmd {
			limits := map[string]any{}
			for _, name := range []string{providerconfig.ModelRequestTimeout, providerconfig.ModelStaleTimeout} {
				if n, err := strconv.Atoi(strings.TrimSpace(values[name])); err == nil && n > 0 {
					limits[name] = n
				}
			}
			said := model + " uses the " + entry.GetDisplayName() + " timeouts again."
			if len(limits) > 0 {
				said = "Saved the timeouts for " + model + "."
			}
			return tea.Batch(j.End(), p.keepLimits(entry, model, limits, said))
		})
}

// keepLimits stores the time limits for one provider model, or removes them when limits is empty, and shows the said message when the
// save succeeds. A key splits at its dots, so a model name with a dot cannot be a single key part. For such a model, keepLimits writes
// the full per-model table with that model in it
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
			return p.hub.Fail(lang.Reason(err))
		}
		value = strings.TrimSpace(string(encoded))
	}
	return p.store(entry, key, value, said)
}
