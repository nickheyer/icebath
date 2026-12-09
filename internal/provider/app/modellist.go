package app

import (
	"cmp"
	"slices"
	"strconv"
	"strings"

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

// modelList is the Model list area page: the limits and abilities set for models, then the everyday model list options, then an
// Advanced row for the rarely changed model list settings
type modelList struct {
	// focus and model select the provider and model for a limits page that opens over this page once the options load. Empty focus
	// skips that page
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
	// had reports whether a limits reading has succeeded. After that, a failed reading keeps the earlier limits listed
	had   bool
	views cards.Watched
	// asked and answered count the limits readings requested and answered so far, so the page drops an answer that arrives after the
	// answer to a later reading. gen counts the changes to the read limits, and the rows rebuild when it changes
	asked, answered int
	gen             uint64
}

// listKey records the inputs that built the rows on a model list page: the gen counter for the read limits, the theme, the count of
// provider name listings kept so far and the setting count on the Advanced row. The page keeps the everyday settings that it lists
// beside the key
type listKey struct {
	gen   uint64
	look  theme.ID
	names uint64
	rare  int
}

// modelRow is a Model list page row: a limit, the row that adds a limit, an option, or the row that opens the advanced settings.
type modelRow struct {
	limit    *providerv1.Limit
	adds     bool
	setting  *configv1.Setting
	advanced bool
}

func (m *modelList) open() tea.Cmd {
	t := m.kit.Env.Theme
	var rows []modelRow
	// Rows returns the last built cells again while the inputs recorded in made and madeOf stay the same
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
		// Rows returns nil during the first limits reading and after readings that all failed, so the page shows the reading state or the
		// error instead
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

// settingsOf returns the model list's everyday settings, and how many it keeps behind Advanced.
func (m *modelList) settingsOf() ([]*configv1.Setting, int) {
	own, ownRare := m.options.Section(modelsconfig.Key)
	return own, len(ownRare)
}

// rows returns the page rows: the limits and the row that adds a limit, the everyday model list options, and Advanced.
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

// limitName returns a sentence phrase for a limit's models: a model on its provider, or all the provider's models.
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

// limitParts returns each value a limit sets in a few words, its context window first.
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

// rare returns how many model list settings sit behind Advanced.
func (m *modelList) rare() int {
	_, own := m.options.Section(modelsconfig.Key)
	return len(own)
}

// load reads the limits again. While no reading has succeeded, a failed reading shows its reason in place of the rows. After a
// successful reading, a failed reading shows its reason under the rows and keeps the earlier limits listed.
func (m *modelList) load() tea.Cmd {
	m.asked++
	asked := m.asked
	return tui.Async(func() func() tea.Cmd {
		limits, err := m.service.Limits(m.kit.Env.Ctx, &providerv1.LimitsRequest{Profile: m.profile})
		return func() tea.Cmd {
			// A later reading answered first, and its answer is newer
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

// limit returns the limit for the provider model from the last reading, or a new limit that sets nothing when no such limit exists
func (m *modelList) limit(provider, model string) *providerv1.Limit {
	for _, limit := range m.limits {
		if limit.GetProvider() == provider && limit.GetModel() == model {
			return limit
		}
	}
	title, _ := m.names.of(m.profile, provider)
	return &providerv1.Limit{Provider: provider, Model: model, ProviderTitle: title}
}

// Asks before a limit is removed, then removes it
func (m *modelList) removeLimit(l *cards.List, limit *providerv1.Limit) tea.Cmd {
	l.Confirm(cards.Question{Text: "Remove the limits for " + limitName(limit) + "? icebath uses the detected values again.", Verb: "Remove"}, func() tea.Cmd {
		m.hub.Busy("Removing...")
		return tui.Call(m.hub, func() (*providerv1.RemoveLimitResponse, error) {
			return m.service.RemoveLimit(m.kit.Env.Ctx, &providerv1.RemoveLimitRequest{Profile: m.profile, Provider: limit.GetProvider(), Model: limit.GetModel()})
		}, func(*providerv1.RemoveLimitResponse) tea.Cmd {
			return tea.Batch(m.hub.PopTo(m.list), m.hub.Done("Removed the limits for "+limitName(limit)+"."), m.load())
		})
	})
	return nil
}

// addLimit adds a limit as a job: first the provider, then one of its models or all of them. The limit's page opens with nothing set, and
// the limit is saved when one of its values is set.
func (m *modelList) addLimit() tea.Cmd {
	j := newJob(m.kit, m.hub, "Add a limit")
	m.hub.Busy("Reading the providers...")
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

// choices returns a pick list for one job step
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
		// The choices never change, so Rows builds the rows once per theme and returns the same rows while that theme stays active. The
		// list treats the same rows as unchanged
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

// pickModel is the job step that picks one of the provider's models or all of them. A model name is typed when the provider's model list
// can't be read.
func (m *modelList) pickModel(j *job, entry tui.Choice) tea.Cmd {
	m.hub.Busy("Fetching the models...")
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

// fieldContext and the other field constants identify the rows on a limit page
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

// abilityTitles are the row titles of the abilities a limit sets, by field
var abilityTitles = map[string]string{fieldTools: "Tools", fieldVision: "Images", fieldReasoning: "Reasoning", fieldCaching: "Prompt caching",
	fieldAnswer: "Answers in reasoning", fieldDeveloper: "Developer instructions"}

// abilityAbout says what each ability a limit sets does when it is on, by field
var abilityAbout = map[string]string{
	fieldTools:     "Whether the model takes tools in its requests.",
	fieldVision:    "Whether the model reads images.",
	fieldReasoning: "Whether the model takes a reasoning effort.",
	fieldCaching:   "Whether requests mark the prompt for the provider to cache.",
	fieldAnswer:    "Whether an answer the model gives only in its reasoning is shown as its answer.",
	fieldDeveloper: "Whether the instructions go to the model as a developer message rather than a system message.",
}

// abilityOf returns the place a limit keeps an ability's setting, by field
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

// limitPage opens a limit's page: its context window, each ability it sets, and the row that removes the limit.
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
			rows := make([][]string, 0, len(fields))
			for _, field := range fields {
				switch field {
				case fieldContext:
					rows = append(rows, []string{"Context", "", windowWords(limit.GetContextWindow())})
				case fieldRemove:
					rows = append(rows, []string{"Remove", "", ""})
				default:
					rows = append(rows, []string{abilityTitles[field], "", ability(*abilityOf(limit, field))})
				}
			}
			return rows
		},
		Detail: func(i int) []string {
			switch {
			case i < 0 || i >= len(fields):
				return nil
			case fields[i] == fieldContext:
				return []string{"Tokens the model reads at once."}
			case abilityAbout[fields[i]] != "":
				return []string{abilityAbout[fields[i]]}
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

// windowWords returns in words the context window that a limit sets, or an empty string when the limit leaves the context window unset.
func windowWords(n int64) string {
	if n <= 0 {
		return ""
	}
	return strs.Count(int(n), "token")
}

// ability says whether a limit grants an ability, and nothing while it leaves it unset.
func ability(on *bool) string {
	switch {
	case on == nil:
		return ""
	case *on:
		return "Yes"
	}
	return "No"
}

// changeLimit changes a limit field with the field's control: a typed context window or a picked ability.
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
		// An empty answer clears the context window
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
	title := abilityTitles[field]
	// The empty key gives the choice back to what icebath finds
	ask := tui.Ask{Empty: func() tea.Cmd {
		*target = nil
		return m.keep(next)
	}}
	return m.kit.PickAsked(m.hub, ask, title, []string{abilityAbout[field]}, "choose", choices, current, func(choice tui.Choice) tea.Cmd {
		on := choice.ID == "yes"
		*target = &on
		return m.keep(next)
	})
}

// Keeps a limit, checked by the server on the way in, and says what it is now
func (m *modelList) keep(limit *providerv1.Limit) tea.Cmd {
	m.hub.Busy("Saving...")
	return tui.Call(m.hub, func() (*providerv1.SetLimitResponse, error) {
		return m.service.SetLimit(m.kit.Env.Ctx, &providerv1.SetLimitRequest{Profile: m.profile, Limit: limit})
	}, func(set *providerv1.SetLimitResponse) tea.Cmd {
		name := limitName(m.limit(limit.GetProvider(), limit.GetModel()))
		done := "Cleared the limits for " + name + "."
		if parts := limitParts(set.GetLimit()); len(parts) > 0 {
			done = "The limits for " + name + " are now " + strings.Join(parts, ", ") + "."
		}
		return tea.Batch(m.hub.Done(done), m.load())
	})
}

// advanced opens the Model list's Advanced page: the model list settings that are rarely changed.
func (m *modelList) advanced() tea.Cmd {
	t := m.kit.Env.Theme
	var rows []*configv1.Setting
	// Rows returns the last built cells again while the inputs recorded in made stay the same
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
