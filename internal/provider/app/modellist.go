package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	providerv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/provider/v1/providerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// modelList manages the Model list screen showing per-model overrides, everyday options, and Advanced settings.
type modelList struct {
	// focus and model open a specific model's limits page once options finish loading.
	focus, model string
	kit          *tui.Kit
	service      providerv1connect.ProviderServiceClient
	settings     configv1connect.ConfigServiceClient
	names        *names
	profile      string
	hub          *cards.Hub
	list         *cards.List
	options      *configapp.Rows
	limits       []*providerv1.Limit
	loaded       bool
	err          error
	// had retains prior limits if a subsequent refresh fails.
	had   bool
	views cards.Watched
	// asked and answered sequence async limit fetches, and gen triggers row rebuilds.
	asked, answered int
	gen             uint64
}

// listKey caches inputs for rendered modelList rows.
type listKey struct {
	gen   uint64
	look  theme.ID
	names uint64
	rare  int
}

// modelRow represents an entry on the Model list screen.
type modelRow struct {
	limit    *providerv1.Limit
	adds     bool
	setting  *configv1.Setting
	advanced bool
}

func (m *modelList) open() tea.Cmd {
	t := m.kit.Env.Theme
	var rows []modelRow
	// Cached cells and inputs to avoid redundant rebuilds while unchanged.
	var cells [][]string
	var made listKey
	var madeOf []*configv1.Setting
	madeOK := false
	m.list = cards.NewList(m.kit.Env, cards.ListSpec{
		Title:   "Model list",
		Glyph:   t.Glyphs.Models,
		Key:     "models",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: pageColumns,
		// Return nil until the first load completes or when initial loads fail so Empty renders loading/error state.
		Rows: func() [][]string {
			if !m.loaded || m.err != nil && !m.had {
				rows, cells, madeOK = nil, nil, false
				return nil
			}
			everyday, rare := m.settingsOf()
			key := listKey{gen: m.gen, look: m.kit.Env.Theme.ID(), names: m.names.seen(), rare: rare}
			if madeOK && made == key && slices.Equal(madeOf, everyday) {
				return cells
			}
			rows = m.rows(everyday)
			cells = make([][]string, len(rows))
			for i, row := range rows {
				cells[i] = m.cells(row)
			}
			made, madeOf, madeOK = key, everyday, true
			return cells
		},
		Group: func(i int) string {
			switch {
			case rows[i].limit != nil, rows[i].adds:
				return "Limits and abilities"
			case rows[i].setting != nil:
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string {
			if row := rows[i]; row.setting != nil {
				return m.options.Detail(row.setting)
			}
			return nil
		},
		Facts: func(i int) []render.Fact { return m.options.Facts(rows[i].setting) },
		Empty: func() string { return tui.Waiting(m.loaded, m.err, "") },
		Free:  map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(rows) {
				return []wm.Hint{{Action: "hub.add", Label: "add"}}
			}
			switch row := rows[i]; {
			case row.limit != nil:
				return []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "hub.remove", Label: "remove"}, {Action: "hub.add", Label: "add"}}
			case row.adds:
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			case row.setting != nil:
				return m.options.Hints(row.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch row := rows[i]; {
				case row.limit != nil:
					return m.limitPage(row.limit.GetProvider(), row.limit.GetModel())
				case row.adds:
					return m.addLimit()
				case row.setting != nil:
					return m.options.Change(row.setting)
				}
				return m.advanced()
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch row := rows[i]; {
				case row.limit != nil:
					return m.removeLimit(l, row.limit)
				case row.setting != nil:
					return m.options.Reset(l, row.setting)
				}
				return nil
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return m.addLimit() },
		},
	})
	m.list.ToggleDetail()
	hub, cmd := m.kit.Show(ModelList, m.list)
	m.hub = hub
	m.options = configapp.NewRows(m.kit, hub, m.settings, m.profile)
	m.options.Watch(m.list)
	return tea.Batch(cmd, m.load(), m.options.Load(func() tea.Cmd {
		if m.focus == "" {
			return nil
		}
		return m.limitPage(m.focus, m.model)
	}))
}

// settingsOf returns everyday model list settings and the count of rare settings under Advanced.
func (m *modelList) settingsOf() ([]*configv1.Setting, int) {
	own, ownRare := m.options.Section(modelsconfig.Key)
	return own, len(ownRare)
}

// rows builds the modelRow slice for everyday settings, limits, and Advanced.
func (m *modelList) rows(everyday []*configv1.Setting) []modelRow {
	rows := make([]modelRow, 0, len(m.limits)+len(everyday)+2)
	for _, limit := range m.limits {
		rows = append(rows, modelRow{limit: limit})
	}
	rows = append(rows, modelRow{adds: true})
	for _, setting := range everyday {
		rows = append(rows, modelRow{setting: setting})
	}
	return append(rows, modelRow{advanced: true})
}

// limitName formats a limit's target model or provider scope for prompts.
func limitName(limit *providerv1.Limit) string {
	if limit.GetModel() == "" {
		return "all " + limit.GetProviderTitle() + " models"
	}
	return limit.GetModel() + " on " + limit.GetProviderTitle()
}

func (m *modelList) cells(row modelRow) []string {
	t := m.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch {
	case row.limit != nil:
		model := cmp.Or(row.limit.GetModel(), "All models")
		return []string{row.limit.GetProviderTitle() + " · " + model, "", render.Dim(strings.Join(limitParts(row.limit), " · "), t)}
	case row.adds:
		return []string{"Add a limit", opens, ""}
	case row.setting != nil:
		return m.options.Cells(row.setting)
	}
	return []string{"Advanced", opens, render.Dim(strs.Count(m.rare(), "setting"), t)}
}

// limitParts formats configured overrides on limit as concise labels.
func limitParts(limit *providerv1.Limit) []string {
	var said []string
	if n := limit.GetContextWindow(); n > 0 {
		said = append(said, strs.Count(int(n), "token"))
	}
	for _, ability := range []struct {
		on   *bool
		name string
	}{{limit.Tools, "tools"}, {limit.Vision, "images"}, {limit.Reasoning, "reasoning"}, {limit.PromptCaching, "prompt caching"},
		{limit.AnswerInReasoning, "answers in reasoning"}, {limit.DeveloperInstructions, "developer instructions"}} {
		switch {
		case ability.on == nil:
		case *ability.on:
			said = append(said, ability.name)
		default:
			said = append(said, "no "+ability.name)
		}
	}
	return said
}

// rare returns the count of rare model list settings under Advanced.
func (m *modelList) rare() int {
	_, own := m.options.Section(modelsconfig.Key)
	return len(own)
}

// load fetches current model limits, retaining earlier results on subsequent refresh failures.
func (m *modelList) load() tea.Cmd {
	m.asked++
	asked := m.asked
	return tui.Async(func() func() tea.Cmd {
		limits, err := m.service.Limits(m.kit.Env.Ctx, &providerv1.LimitsRequest{Profile: m.profile})
		return func() tea.Cmd {
			// Discard stale responses if a newer request already completed.
			if asked < m.answered {
				return nil
			}
			m.answered = asked
			m.loaded, m.err = true, err
			if err == nil {
				m.limits, m.had = limits.GetLimits(), true
			}
			m.gen++
			m.list.Refresh()
			m.views.Refresh()
			if err != nil {
				return m.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// limit returns the matching Limit from m.limits, or a blank Limit for that provider/model.
func (m *modelList) limit(provider, model string) *providerv1.Limit {
	for _, limit := range m.limits {
		if limit.GetProvider() == provider && limit.GetModel() == model {
			return limit
		}
	}
	title, _ := m.names.of(m.profile, provider)
	return &providerv1.Limit{Provider: provider, Model: model, ProviderTitle: title}
}

// removeLimit confirms and deletes a model or provider limit override.
func (m *modelList) removeLimit(l *cards.List, limit *providerv1.Limit) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove limits for " + limitName(limit) + "? icebath will use detected values again.", Verb: "Remove"}, func() tea.Cmd {
		m.hub.Busy("Removing...")
		return tui.Call(m.hub, func() (*providerv1.RemoveLimitResponse, error) {
			return m.service.RemoveLimit(m.kit.Env.Ctx, &providerv1.RemoveLimitRequest{Profile: m.profile, Provider: limit.GetProvider(), Model: limit.GetModel()})
		}, func(*providerv1.RemoveLimitResponse) tea.Cmd {
			return tea.Batch(m.hub.PopTo(m.list), m.hub.Done("Removed limits for "+limitName(limit)+"."), m.load())
		})
	})
	return nil
}

// addLimit launches the wizard to choose a provider and model for a new limit override.
func (m *modelList) addLimit() tea.Cmd {
	j := newJob(m.kit, m.hub, "Add a limit")
	m.hub.Busy("Loading providers...")
	return tui.Call(m.hub, func() (*providerv1.ListResponse, error) {
		return m.service.List(m.kit.Env.Ctx, &providerv1.ListRequest{Profile: m.profile})
	}, func(response *providerv1.ListResponse) tea.Cmd {
		m.hub.Quiet()
		var choices []tui.Choice
		for _, entry := range response.GetProviders() {
			choices = append(choices, tui.Choice{ID: entry.GetName(), Title: entry.GetDisplayName(), Detail: stateOf(entry)})
		}
		return j.Show(m.choices(j.title, "Pick a provider.", choices, func(choice tui.Choice) tea.Cmd {
			return m.pickModel(j, choice)
		}))
	})
}

// choices builds a selection list for a wizard step.
func (m *modelList) choices(title, intro string, choices []tui.Choice, pick func(choice tui.Choice) tea.Cmd) *cards.List {
	t := m.kit.Env.Theme
	var rows [][]string
	var look theme.ID
	list := cards.NewList(m.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Models,
		Key:     "models:" + title,
		Context: cards.HubContext,
		Primary: "hub.use",
		Pick:    true,
		Intro:   func() []string { return []string{intro} },
		Columns: []render.Column{{Flex: 1}},
		// Cache rows per theme so the list treats unchanged slices as static.
		Rows: func() [][]string {
			if now := m.kit.Env.Theme; rows == nil || look != now.ID() {
				look, rows = now.ID(), make([][]string, len(choices))
				for i, choice := range choices {
					rows[i] = []string{choice.Title}
				}
			}
			return rows
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(choices) || choices[i].Detail == "" {
				return nil
			}
			return []string{choices[i].Detail}
		},
		Empty: func() string { return "No providers yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(choices) {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: cmp.Or(strings.ToLower(choices[i].Verb), "choose")}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.use": func(_ *cards.List, i int) tea.Cmd { return pick(choices[i]) }},
	})
	list.ToggleDetail()
	list.Refresh()
	return list
}

// pickModel prompts for a model from entry (or all models), falling back to manual entry if unlisted.
func (m *modelList) pickModel(j *job, entry tui.Choice) tea.Cmd {
	m.hub.Busy("Fetching models...")
	return tui.Async(func() func() tea.Cmd {
		response, err := m.service.Models(m.kit.Env.Ctx, &providerv1.ModelsRequest{Profile: m.profile, Provider: entry.ID})
		return func() tea.Cmd {
			m.hub.Quiet()
			choices := []tui.Choice{{ID: "", Title: "All models", Detail: "Models without their own limits"}}
			for _, detail := range response.GetDetails() {
				said := ""
				if n := detail.GetContext(); n > 0 {
					said = strs.Count(int(n), "token")
				}
				choices = append(choices, tui.Choice{ID: detail.GetId(), Title: detail.GetId(), Detail: said, Verb: "Add"})
			}
			typed := err != nil || response.GetUnlisted() != ""
			if typed {
				choices = append(choices, tui.Choice{ID: "\x00", Title: "Other model", Detail: cmp.Or(response.GetUnlisted(), lang.Reason(err))})
			}
			return j.Show(m.choices(j.title, "Pick a model from "+entry.Title+".", choices, func(choice tui.Choice) tea.Cmd {
				if choice.ID != "\x00" {
					return tea.Batch(j.End(), m.limitPage(entry.ID, choice.ID))
				}
				field := cards.Field{ID: "model", Label: "Model", Help: "Enter the exact model ID used by " + entry.Title + "."}
				return j.Ask("", []cards.Field{field}, "Add", func(values map[string]string) tea.Cmd {
					return tea.Batch(j.End(), m.limitPage(entry.ID, strings.TrimSpace(values["model"])))
				})
			}))
		}
	})
}

// Limit page row field identifiers.
const (
	fieldContext   = "context"
	fieldTools     = "tools"
	fieldVision    = "vision"
	fieldReasoning = "reasoning"
	fieldCaching   = "caching"
	fieldAnswer    = "answer"
	fieldDeveloper = "developer"
	fieldRemove    = "remove"
)

// abilityTitles maps limit ability fields to row titles.
var abilityTitles = sync.OnceValue(func() map[string]string {
	return map[string]string{fieldTools: "Tools", fieldVision: "Images", fieldReasoning: "Reasoning", fieldCaching: "Prompt caching",
		fieldAnswer: "Answers in reasoning", fieldDeveloper: "Developer instructions"}
})

// abilityAbout describes each configurable model capability override.
var abilityAbout = sync.OnceValue(func() map[string]string {
	return map[string]string{
		fieldTools:     "Whether the model supports tool calling.",
		fieldVision:    "Whether the model accepts image inputs.",
		fieldReasoning: "Whether the model accepts a reasoning effort setting.",
		fieldCaching:   "Whether requests mark prompts for provider caching.",
		fieldAnswer:    "Whether replies returned only in reasoning fields become the final answer.",
		fieldDeveloper: "Whether instructions use the developer role instead of system.",
	}
})

// abilityOf returns a pointer to the boolean capability field on limit.
func abilityOf(limit *providerv1.Limit, field string) **bool {
	switch field {
	case fieldTools:
		return &limit.Tools
	case fieldVision:
		return &limit.Vision
	case fieldReasoning:
		return &limit.Reasoning
	case fieldCaching:
		return &limit.PromptCaching
	case fieldAnswer:
		return &limit.AnswerInReasoning
	case fieldDeveloper:
		return &limit.DeveloperInstructions
	}
	return nil
}

// limitPage opens the detail editor for a provider or model limit.
func (m *modelList) limitPage(provider, model string) tea.Cmd {
	t := m.kit.Env.Theme
	fields := []string{fieldContext, fieldTools, fieldVision, fieldReasoning, fieldCaching, fieldAnswer, fieldDeveloper, fieldRemove}
	current := func() *providerv1.Limit { return m.limit(provider, model) }
	list := cards.NewList(m.kit.Env, cards.ListSpec{
		Title:   current().GetProviderTitle() + " · " + cmp.Or(model, "All models"),
		Glyph:   t.Glyphs.Models,
		Key:     "models:limit:" + provider + ":" + model,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: pageColumns,
		Rows: func() [][]string {
			limit := current()
			titles := abilityTitles()
			rows := make([][]string, 0, len(fields))
			for _, field := range fields {
				switch field {
				case fieldContext:
					rows = append(rows, []string{"Context", "", windowWords(limit.GetContextWindow())})
				case fieldRemove:
					rows = append(rows, []string{"Remove", "", ""})
				default:
					rows = append(rows, []string{titles[field], "", ability(*abilityOf(limit, field))})
				}
			}
			return rows
		},
		Detail: func(i int) []string {
			switch {
			case i < 0 || i >= len(fields):
				return nil
			case fields[i] == fieldContext:
				return []string{"Context window size in tokens."}
			case abilityAbout()[fields[i]] != "":
				return []string{abilityAbout()[fields[i]]}
			}
			return nil
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i < 0 || i >= len(fields):
				return nil
			case fields[i] == fieldRemove:
				return []wm.Hint{{Action: "hub.use", Label: "remove"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{"hub.use": func(l *cards.List, i int) tea.Cmd { return m.changeLimit(l, current(), fields[i]) }},
	})
	list.ToggleDetail()
	list.Refresh()
	m.views.Add(list)
	return m.hub.Push(list)
}

// windowWords formats a context window token count, or empty if unset.
func windowWords(n int64) string {
	if n <= 0 {
		return ""
	}
	return strs.Count(int(n), "token")
}

// ability formats an optional capability boolean as Yes, No, or empty.
func ability(on *bool) string {
	switch {
	case on == nil:
		return ""
	case *on:
		return "Yes"
	}
	return "No"
}

// changeLimit prompts to edit a context window or boolean capability override.
func (m *modelList) changeLimit(l *cards.List, limit *providerv1.Limit, field string) tea.Cmd {
	next := &providerv1.Limit{Provider: limit.GetProvider(), Model: limit.GetModel(), ContextWindow: limit.GetContextWindow(), Tools: limit.Tools,
		Vision: limit.Vision, Reasoning: limit.Reasoning, PromptCaching: limit.PromptCaching, AnswerInReasoning: limit.AnswerInReasoning,
		DeveloperInstructions: limit.DeveloperInstructions}
	switch field {
	case fieldRemove:
		return m.removeLimit(l, limit)
	case fieldContext:
		input := cards.Field{Label: "Context", Select: true, Value: map[bool]string{true: strconv.FormatInt(limit.GetContextWindow(), 10)}[limit.GetContextWindow() > 0],
			Unit: "tokens", Help: "Leave empty to use the detected context window.", Check: func(text string) string {
				if n, err := strconv.ParseInt(strings.ReplaceAll(strings.TrimSpace(text), ",", ""), 10, 64); strings.TrimSpace(text) != "" && (err != nil || n < 0) {
					return "a whole number"
				}
				return ""
			}}
		// Empty input clears the custom context window.
		return m.kit.AskAny(m.hub, "Context", input, "Save", func(text string) tea.Cmd {
			next.ContextWindow, _ = strconv.ParseInt(strings.ReplaceAll(text, ",", ""), 10, 64)
			return m.keep(next)
		})
	}
	target := abilityOf(next, field)
	if target == nil {
		return nil
	}
	held := map[bool]string{true: "yes", false: "no"}
	current := ""
	if *target != nil {
		current = held[**target]
	}
	choices := []tui.Choice{{ID: "yes", Title: "Yes"}, {ID: "no", Title: "No"}}
	title := abilityTitles()[field]
	// Clearing the selection reverts the capability to auto-detection.
	ask := tui.Ask{Empty: func() tea.Cmd {
		*target = nil
		return m.keep(next)
	}}
	return m.kit.PickAsked(m.hub, ask, title, []string{abilityAbout()[field]}, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
		on := choice.ID == "yes"
		*target = &on
		return m.keep(next)
	})
}

// keep saves updated model limits via the provider service.
func (m *modelList) keep(limit *providerv1.Limit) tea.Cmd {
	m.hub.Busy("Saving...")
	return tui.Call(m.hub, func() (*providerv1.SetLimitResponse, error) {
		return m.service.SetLimit(m.kit.Env.Ctx, &providerv1.SetLimitRequest{Profile: m.profile, Limit: limit})
	}, func(set *providerv1.SetLimitResponse) tea.Cmd {
		name := limitName(m.limit(limit.GetProvider(), limit.GetModel()))
		done := "Cleared limits for " + name + "."
		if parts := limitParts(set.GetLimit()); len(parts) > 0 {
			done = "Limits for " + name + " set to " + strings.Join(parts, ", ") + "."
		}
		return tea.Batch(m.hub.Done(done), m.load())
	})
}

// advanced opens the Advanced page for rarely changed model list settings.
func (m *modelList) advanced() tea.Cmd {
	t := m.kit.Env.Theme
	var rows []*configv1.Setting
	// Cached cells and inputs to avoid redundant rebuilds while unchanged.
	var cells [][]string
	var made listKey
	madeOK := false
	var list *cards.List
	list = cards.NewList(m.kit.Env, cards.ListSpec{
		Title:   "Advanced",
		Glyph:   t.Glyphs.Models,
		Key:     "models:advanced",
		Context: cards.HubContext,
		Primary: "hub.use",

		Columns: pageColumns,
		Rows: func() [][]string {
			_, rare := m.options.Section(modelsconfig.Key)
			look := m.kit.Env.Theme
			key := listKey{gen: m.gen, look: look.ID(), names: m.names.seen()}
			if madeOK && made == key && slices.Equal(rows, rare) {
				return cells
			}
			rows = rare
			cells = make([][]string, 0, len(rows))
			for _, setting := range rows {
				cells = append(cells, m.options.Cells(setting))
			}
			made, madeOK = key, true
			return cells
		},
		Detail: func(i int) []string {
			if i < len(rows) {
				return m.options.Detail(rows[i])
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if i < len(rows) {
				return m.options.Facts(rows[i])
			}
			return nil
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= 0 && i < len(rows) {
				return m.options.Hints(rows[i])
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i >= 0 && i < len(rows) {
					return m.options.Change(rows[i])
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < len(rows) {
					return m.options.Reset(l, rows[i])
				}
				return nil
			},
		},
	})
	list.ToggleDetail()
	list.Refresh()
	m.options.Watch(list)
	m.views.Add(list)
	return m.hub.Push(list)
}
