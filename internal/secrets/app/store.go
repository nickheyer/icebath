package app

import (
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	secretsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/secrets/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// act identifies the action performed by a store page row.
type act int

const (
	none act = iota
	turn
	setup
	variables
	fetch
	preview
	replace
	forget
	part
)

// storeRow represents an item on a store's detail page.
type storeRow struct {
	act act
	// part is the section key opened by the row.
	part     string
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

// storePage opens the detail page for a single secret store.
func (p *page) storePage(name string) tea.Cmd {
	source := p.find(name)
	if source == nil {
		return nil
	}
	t := p.kit.Env.Theme
	var shown []storeRow
	var view *cards.List
	opened := false
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		OnFocus: func(*cards.List) tea.Cmd {
			if !opened || p.hub.Top() != view {
				return nil
			}
			opened = false
			return p.load(nil)
		},
		Title:   source.GetLabel(),
		Glyph:   t.Glyphs.Keys,
		Key:     Screen + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return p.storeState(name) },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.storeRows(name)
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.storeCells(name, r)
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].setting != nil || shown[i].advanced || shown[i].act == part {
				return "Options"
			}
			return ""
		},
		Detail: func(i int) []string { return p.storeDetail(name, shown[i]) },
		Facts: func(i int) []render.Fact {
			if source := p.find(name); source != nil && shown[i].act == fetch {
				return fetchFacts(source)
			}
			return p.options.Facts(shown[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "Secret store "+source.GetLabel()+" not found.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return p.storeHints(name, shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				now := p.find(name)
				if now == nil {
					return nil
				}
				r := shown[i]
				switch r.act {
				case turn:
					return p.change(func() (*secretsv1.ChangeResponse, error) {
						return p.service.Switch(p.kit.Env.Ctx, &secretsv1.SwitchRequest{Profile: p.profile, Name: name, On: !now.GetEnabled()})
					}, nil)
				case setup:
					return p.own(name).Setup(p.steps(), now)
				case variables:
					return p.variablesPage(name)
				case fetch:
					return p.fetchNow(now)
				case preview:
					return p.previewPage(now)
				case replace:
					return p.own(name).Token(p.steps(), now)
				case forget:
					return p.forget(l, now)
				case part:
					return p.partPage(name, r.part)
				}
				switch {
				case r.setting != nil:
					opened = true
					return p.options.Change(r.setting)
				case r.advanced:
					if _, _, open := p.storeOptions(name); open != nil {
						opened = true
						return open()
					}
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// storeState returns the header line summarizing store status, fill count, and missing prerequisites.
func (p *page) storeState(name string) []string {
	source := p.find(name)
	if source == nil {
		return nil
	}
	t := p.kit.Env.Theme
	lacks := strs.Full(source.GetLacks())
	switch {
	case !source.GetEnabled():
		return []string{strings.TrimSpace("Off. " + lacks)}
	case lacks != "":
		return []string{render.Warm("On. "+lacks, t)}
	case source.GetFills() == 0:
		return []string{render.Good("On.", t) + " No variables filled yet."}
	}
	return []string{render.Good("On.", t) + " Fills " + strs.Count(int(source.GetFills()), "variable") + "."}
}

// storeRows builds the action and setting rows for a store page.
func (p *page) storeRows(name string) []storeRow {
	source := p.find(name)
	if source == nil {
		return nil
	}
	own := p.own(name)
	rows := []storeRow{{act: turn}}
	if own.Setup != nil {
		rows = append(rows, storeRow{act: setup})
	}
	if source.GetShape() == "mapped" {
		rows = append(rows, storeRow{act: variables})
	}
	// Allow fetch and preview unless prerequisites are missing (failed fetches can be retried).
	if source.GetEnabled() && (source.GetNeeds() == "" || source.GetNeeds() == "Failed") {
		rows = append(rows, storeRow{act: preview}, storeRow{act: fetch})
	}
	if source.GetTokenSet() {
		if own.Token != nil {
			rows = append(rows, storeRow{act: replace})
		}
		rows = append(rows, storeRow{act: forget})
	}
	shown, advanced, _ := p.storeOptions(name)
	for _, setting := range shown {
		rows = append(rows, storeRow{setting: setting})
	}
	for _, each := range own.Parts {
		if p.options.Info(each.Section) != nil {
			rows = append(rows, storeRow{act: part, part: each.Section})
		}
	}
	if advanced != nil {
		rows = append(rows, storeRow{advanced: true, cells: advanced})
	}
	return rows
}

// storeOptions returns the store's settings and optional advanced-settings row.
func (p *page) storeOptions(name string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	source := p.find(name)
	if source == nil {
		return nil, nil, nil
	}
	everyday, rare := p.options.Own(source.GetSection())
	if cells, open, ok := p.options.OwnAdvanced(source.GetSection()); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}

func (p *page) storeCells(name string, r storeRow) []string {
	source := p.find(name)
	t := p.kit.Env.Theme
	opens := render.Dim(t.Glyphs.Forward, t)
	switch r.act {
	case turn:
		if source.GetEnabled() {
			return []string{"Disable", "", ""}
		}
		return []string{"Enable", "", ""}
	case setup:
		return []string{"Set up", opens, ""}
	case variables:
		return []string{"Variables", opens, strs.Count(len(source.GetBindings()), "variable")}
	case fetch:
		return []string{"Fetch now", "", ""}
	case preview:
		return []string{"Preview", opens, ""}
	case replace:
		return []string{"Replace the token", "", ""}
	case forget:
		return []string{"Remove the token", "", ""}
	case part:
		info := p.options.Info(r.part)
		everyday, rare := p.options.Own(r.part)
		return []string{info.GetTitle(), opens, render.Dim(strs.Count(len(everyday)+len(rare), "setting"), t)}
	}
	if r.setting != nil {
		return p.options.Cells(r.setting)
	}
	return r.cells
}

func (p *page) storeHints(name string, r storeRow) []wm.Hint {
	source := p.find(name)
	switch r.act {
	case turn:
		if source.GetEnabled() {
			return []wm.Hint{{Action: "hub.use", Label: "disable"}}
		}
		return []wm.Hint{{Action: "hub.use", Label: "enable"}}
	case setup, variables, part, preview:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	case fetch:
		return []wm.Hint{{Action: "hub.use", Label: "fetch"}}
	case replace:
		return []wm.Hint{{Action: "hub.use", Label: "replace"}}
	case forget:
		return []wm.Hint{{Action: "hub.use", Label: "remove"}}
	}
	if r.setting != nil {
		return p.options.Hints(r.setting)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}}
}

// storeDetail returns description lines for the selected store row.
func (p *page) storeDetail(name string, r storeRow) []string {
	source := p.find(name)
	if source == nil {
		return nil
	}
	label := source.GetLabel()
	switch r.act {
	case turn:
		switch {
		case source.GetEnabled() && source.GetTokenSet():
			return []string{"Stop loading variables from " + label + " without removing its settings or token."}
		case source.GetEnabled():
			return []string{"Stop loading variables from " + label + " without removing its settings."}
		}
		return []string{"Load variables from " + label + " now and whenever icebath starts."}
	case setup:
		return []string{"Set up how " + label + " signs in, step by step."}
	case variables:
		return []string{"Variables filled by " + label + " from configured references."}
	case fetch:
		return p.fetched(source)
	case preview:
		return []string{"Preview which variables " + label + " would set without applying changes."}
	case replace:
		return []string{"Enter a new token. Once " + label + " accepts it, icebath saves it in your keys file."}
	case forget:
		return []string{"Remove " + source.GetTokenEnv() + ", the " + label + " token, from your keys file."}
	case part:
		return []string{strs.Full(p.options.Info(r.part).GetDescription())}
	}
	if r.setting != nil {
		return p.options.Detail(r.setting)
	}
	return []string{"Advanced " + label + " settings."}
}

// fetched returns description lines for the Fetch now row, including the last error and warnings.
func (p *page) fetched(source *secretsv1.Source) []string {
	t := p.kit.Env.Theme
	lines := []string{"Fetch variables from " + source.GetLabel() + " now."}
	if failure := source.GetError(); failure != "" && source.GetNeeds() == "" {
		lines = append(lines, render.Warm("Last fetch failed. "+strs.Full(failure), t))
	}
	for _, warning := range source.GetWarnings() {
		lines = append(lines, render.Warm(strs.Full(warning), t))
	}
	return lines
}

// fetchFacts returns labeled fact rows summarizing the last fetch's variable outcomes.
func fetchFacts(source *secretsv1.Source) []render.Fact {
	return []render.Fact{{Label: "Set", Value: strings.Join(source.GetApplied(), ", ")},
		{Label: "Left as you set them", Value: strings.Join(source.GetExisting(), ", ")},
		{Label: "Set by an earlier store", Value: strings.Join(source.GetClaimed(), ", ")},
		{Label: "Contain a store token", Value: strings.Join(source.GetProtected(), ", ")},
		{Label: "Not variable names", Value: strings.Join(source.GetInvalid(), ", ")}}
}

// fetchNow reloads all stores and displays the result for source.
func (p *page) fetchNow(source *secretsv1.Source) tea.Cmd {
	name, label := source.GetName(), source.GetLabel()
	p.hub.Busy("Fetching from " + label + "...")
	return tui.Call(p.hub, func() (*secretsv1.SourcesResponse, error) {
		return p.service.Reload(p.kit.Env.Ctx, &secretsv1.ReloadRequest{Profile: p.profile})
	}, func(response *secretsv1.SourcesResponse) tea.Cmd {
		// Supersede any earlier pending reads.
		p.asked++
		p.heard, p.loaded, p.err, p.state = p.asked, true, nil, response
		p.refresh()
		now := p.find(name)
		switch {
		case now == nil:
			return nil
		case now.GetError() != "":
			return p.hub.Fail(label + " could not be read. " + strs.Full(now.GetError()))
		}
		return p.hub.Done(label + " set " + strs.Count(len(now.GetApplied()), "variable") + ".")
	})
}

// forget confirms and removes the store's token from the keys file.
func (p *page) forget(l *cards.List, source *secretsv1.Source) tea.Cmd {
	name, label := source.GetName(), source.GetLabel()
	question := cards.Question{Text: "Remove the " + label + " token from your keys file? " + label + " cannot sign in until you set it " +
		"up again.", Verb: "Remove", Deletes: true}
	l.Confirm(question, func() tea.Cmd {
		return p.change(func() (*secretsv1.ChangeResponse, error) {
			return p.service.Forget(p.kit.Env.Ctx, &secretsv1.ForgetRequest{Profile: p.profile, Name: name})
		}, nil)
	})
	return nil
}

// partPage opens a sub-section settings page for a store.
func (p *page) partPage(name, section string) tea.Cmd {
	info := p.options.Info(section)
	if info == nil {
		return nil
	}
	var shown []*configv1.Setting
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   info.GetTitle(),
		Glyph:   p.kit.Env.Theme.Glyphs.Settings,
		Key:     Screen + ":" + name + ":" + section,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   func() []string { return []string{strs.Full(info.GetDescription())} },
		Columns: configapp.Columns,
		Rows: func() [][]string {
			everyday, rare := p.options.Own(section)
			shown = append(everyday, rare...)
			cells := make([][]string, len(shown))
			for i, setting := range shown {
				cells[i] = p.options.Cells(setting)
			}
			return cells
		},
		Detail: func(i int) []string { return p.options.Detail(shown[i]) },
		Facts:  func(i int) []render.Fact { return p.options.Facts(shown[i]) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "No settings yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return p.options.Hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":    func(_ *cards.List, i int) tea.Cmd { return p.options.Change(shown[i]) },
			"hub.remove": func(l *cards.List, i int) tea.Cmd { return p.options.Reset(l, shown[i]) },
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// outcomes maps preview and apply action codes to display labels.
var outcomes = sync.OnceValue(func() map[string]string {
	return map[string]string{"export": "Sets it", "override": "Replaces existing value", "skip_set": "Keeps existing value",
		"skip_token": "Preserved: secret-store token", "skip_protected": "Preserved: managed by icebath",
		"skip_invalid": "Skipped: invalid variable name", "unresolved": "Not found in store", "exported": "Set", "overrode": "Replaced existing value"}
})

// outcome returns the display text for a preview action code.
func outcome(action string) string {
	if said, ok := outcomes()[action]; ok {
		return said
	}
	return "Unchanged"
}

// previewPage opens a dry-run preview of variables the store would set, with an action to apply them.
func (p *page) previewPage(source *secretsv1.Source) tea.Cmd {
	name, label := source.GetName(), source.GetLabel()
	var found *secretsv1.PreviewResponse
	var failure error
	// Build rows once after preview completes since bulk stores may return hundreds of variables.
	var rows [][]string
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   label + " preview",
		Key:     Screen + ":" + name + ":preview",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}},
		Rows:    func() [][]string { return rows },
		Empty:   func() string { return tui.Waiting(found != nil, failure, "No variables yet.") },
		Free:    map[string]bool{"hub.use": true},
		Hints:   func(*cards.List, int) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: "fetch"}} },
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Fetching from " + label + "...")
				return tui.Call(p.hub, func() (*secretsv1.PreviewResponse, error) {
					return p.service.Preview(p.kit.Env.Ctx, &secretsv1.PreviewRequest{Profile: p.profile, Name: name, Apply: true})
				}, func(done *secretsv1.PreviewResponse) tea.Cmd {
					set := 0
					for _, o := range done.GetOutcomes() {
						if o.GetAction() == "exported" || o.GetAction() == "overrode" {
							set++
						}
					}
					// Close the preview view if still open.
					return tea.Batch(p.hub.Close(view), p.hub.Done(label+" set "+strs.Count(set, "variable")+"."), p.load(nil))
				})
			},
		},
	})
	read := tui.Async(func() func() tea.Cmd {
		response, err := p.service.Preview(p.kit.Env.Ctx, &secretsv1.PreviewRequest{Profile: p.profile, Name: name})
		return func() tea.Cmd {
			found, failure = response, err
			if found == nil {
				found = &secretsv1.PreviewResponse{}
			}
			rows = make([][]string, len(found.GetOutcomes()))
			for i, o := range found.GetOutcomes() {
				rows[i] = []string{o.GetName(), outcome(o.GetAction())}
			}
			view.Refresh()
			if err != nil {
				return p.hub.Fail(label + " could not be read. " + strs.Full(lang.Reason(err)))
			}
			return nil
		}
	})
	return tea.Batch(p.hub.Push(view), read)
}
