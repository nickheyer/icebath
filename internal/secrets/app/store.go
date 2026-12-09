package app

import (
	"strings"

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

// act is the action that a row on a store page performs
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

// storeRow is a row on a store page: an action, a part that the store adds, an option, or the advanced options row with its cells
type storeRow struct {
	act act
	// Section of the part the row opens
	part     string
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

// storePage opens a store page over the first view: the store state as a sentence, rows to turn the store on or off, set it up, see its
// variables, fetch now and manage its token, then its options and the parts that the store adds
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
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "There is no secret store "+source.GetLabel()+".") },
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

// storeState returns the first line on a store page: whether the store is on, how many variables it fills, and the problem that keeps it
// from working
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
	return []string{render.Good("On.", t) + " It fills " + strs.Count(int(source.GetFills()), "variable") + "."}
}

// storeRows lists the rows on a store page for the current store state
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
	// A fetch is useful while no missing requirement keeps the store from working. A store with a failed last fetch can also fetch again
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

// storeOptions returns the settings in the store section only, the cells for the advanced options row and the function that opens that row.
// When there are only a few advanced options, it lists them with the others and returns nil cells and a nil open function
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

// storeDetail returns the lines under the store page rows that describe the current row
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
		return []string{"The variables " + label + " fills, each with the reference that holds its value."}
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

// fetched returns the lines under the row that fetches a store again: what the row does, and what went wrong at the last fetch. The last
// fetch's variables are facts.
func (p *page) fetched(source *secretsv1.Source) []string {
	t := p.kit.Env.Theme
	lines := []string{"Ask " + source.GetLabel() + " for its variables again now."}
	if failure := source.GetError(); failure != "" && source.GetNeeds() == "" {
		lines = append(lines, render.Warm("Its last fetch failed. "+strs.Full(failure), t))
	}
	for _, warning := range source.GetWarnings() {
		lines = append(lines, render.Warm(strs.Full(warning), t))
	}
	return lines
}

// fetchFacts returns the last fetch's variables by outcome: set, left as you set them, set by an earlier store in Order, skipped because
// they contain a store token, and refused because they are not variable names.
func fetchFacts(source *secretsv1.Source) []render.Fact {
	return []render.Fact{{Label: "Set", Value: strings.Join(source.GetApplied(), ", ")},
		{Label: "Left as you set them", Value: strings.Join(source.GetExisting(), ", ")},
		{Label: "Set by an earlier store", Value: strings.Join(source.GetClaimed(), ", ")},
		{Label: "Contain a store token", Value: strings.Join(source.GetProtected(), ", ")},
		{Label: "Not variable names", Value: strings.Join(source.GetInvalid(), ", ")}}
}

// fetchNow fetches every store again and reports the variables that this store set
func (p *page) fetchNow(source *secretsv1.Source) tea.Cmd {
	name, label := source.GetName(), source.GetLabel()
	p.hub.Busy("Fetching from " + label + "...")
	return tui.Call(p.hub, func() (*secretsv1.SourcesResponse, error) {
		return p.service.Reload(p.kit.Env.Ctx, &secretsv1.ReloadRequest{Profile: p.profile})
	}, func(response *secretsv1.SourcesResponse) tea.Cmd {
		// The stores from this fetch replace any read requested earlier, and the answer to that read is dropped when it arrives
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

// forget asks before removing the store token from the keys file, then removes it
func (p *page) forget(l *cards.List, source *secretsv1.Source) tea.Cmd {
	name, label := source.GetName(), source.GetLabel()
	question := cards.Question{Text: "Remove the " + label + " token from your keys file? " + label + " can't sign in until you set it " +
		"up again.", Verb: "Remove", Deletes: true}
	l.Confirm(question, func() tea.Cmd {
		return p.change(func() (*secretsv1.ChangeResponse, error) {
			return p.service.Forget(p.kit.Env.Ctx, &secretsv1.ForgetRequest{Profile: p.profile, Name: name})
		}, nil)
	})
	return nil
}

// partPage opens the options for a store part over the store page, such as the Bitwarden offline copy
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

// outcomes maps each fetch action to the words for what a fetch would do with a variable, or did once it ran
var outcomes = map[string]string{"export": "Sets it", "override": "Replaces your value", "skip_set": "Keeps your value",
	"skip_token": "Preserved: secret-store token", "skip_protected": "Preserved: set by icebath itself",
	"skip_invalid": "Skipped: not a variable name", "unresolved": "Not found in the store", "exported": "Set", "overrode": "Replaced your value"}

// outcome returns the words for what a fetch does with a variable, or Unchanged when outcomes has no words for the action
func outcome(action string) string {
	if said, ok := outcomes[action]; ok {
		return said
	}
	return "Unchanged"
}

// previewPage opens a page that fetches the store without setting anything and lists what the fetch would do with each variable, with a key
// that fetches for real
func (p *page) previewPage(source *secretsv1.Source) tea.Cmd {
	name, label := source.GetName(), source.GetLabel()
	var found *secretsv1.PreviewResponse
	var failure error
	// rows has one row per variable and is built once the preview answers, because a store that fills every variable in it may list
	// hundreds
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
					// The preview closes wherever it sits in the hub, and Close does nothing when the user already left it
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
