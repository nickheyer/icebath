package app

import (
	"cmp"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	migratev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// plan displays the import preview for a source, allowing item, option, and conflict choices before applying.
type plan struct {
	kit     *tui.Kit
	service migratev1connect.MigrateServiceClient
	profile string
	hub     *cards.Hub
	source  *migratev1.Source
	// Current user selections.
	ask *migratev1.Ask
	// Callback to refresh the sources list after an import.
	ended   func() tea.Cmd
	list    *cards.List
	planned *migratev1.PlanResponse
	loaded  bool
	err     error
}

func (p *plan) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   p.source.GetTitle(),
		Glyph:   t.Glyphs.Plan,
		Key:     Screen + ".plan",
		Context: cards.HubContext,
		Shared:  []string{migrateContext},
		Primary: "migrate.take",
		Columns: []render.Column{{}, {Rank: render.Stays}, {Flex: 1, Rank: -1}, {}},
		Rows:    p.cells,
		Group: func(i int) string {
			if item := p.at(i); item != nil {
				return p.kindTitle(item.GetKind())
			}
			return ""
		},
		Words: func(i int) string {
			if item := p.at(i); item != nil {
				return strings.Join([]string{item.GetKey(), item.GetFrom(), item.GetOptionId(), item.GetPart()}, " ")
			}
			return ""
		},
		Detail: func(i int) []string {
			if item := p.at(i); item != nil {
				return p.detail(item)
			}
			return nil
		},
		Facts: func(i int) []render.Fact {
			if item := p.at(i); item != nil {
				return p.facts(item)
			}
			return nil
		},
		// IntroFacts stays stable across refreshes because source and target are known upfront.
		IntroFacts: p.introFacts,
		Status:     p.status,
		Empty:      func() string { return tui.Waiting(p.loaded, p.err, "No items to import.") },
		Free:       map[string]bool{"migrate.keys": true, "migrate.into": true, "migrate.value": true, "migrate.run": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var hints []wm.Hint
			if item := p.at(i); item != nil && item.GetState() != migratev1.State_STATE_REFUSED {
				label := "take"
				if item.GetComes() {
					label = "leave"
				}
				hints = append(hints, wm.Hint{Action: "migrate.take", Label: label})
				if len(item.GetSettles()) > 0 {
					hints = append(hints, wm.Hint{Action: "migrate.settle", Label: "settle"})
				}
				if item.GetOptionId() != "" {
					hints = append(hints, wm.Hint{Action: "migrate.part", Label: "part"})
				}
			}
			keys := "keys"
			if p.ask.GetKeys() {
				keys = "no keys"
			}
			hints = append(hints, wm.Hint{Action: "migrate.keys", Label: keys}, wm.Hint{Action: "migrate.into", Label: "into"})
			if len(p.source.GetFields()) > 0 {
				hints = append(hints, wm.Hint{Action: "migrate.value", Label: "value"})
			}
			return append(hints, wm.Hint{Action: "migrate.run", Label: "import"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"migrate.take":   p.on(p.take),
			"migrate.settle": p.on(p.settle),
			"migrate.part":   p.on(p.part),
			"migrate.keys": func(*cards.List, int) tea.Cmd {
				p.ask.Keys = !p.ask.GetKeys()
				return p.load("Planning...")
			},
			"migrate.into":  func(*cards.List, int) tea.Cmd { return p.into() },
			"migrate.value": func(*cards.List, int) tea.Cmd { return p.value() },
			"migrate.run":   func(*cards.List, int) tea.Cmd { return p.run() },
			"hub.refresh":   func(*cards.List, int) tea.Cmd { return p.load("Refreshing plan...") },
		},
	})
	p.list.ToggleDetail()
	return tea.Batch(p.hub.Push(p.list), p.load("Loading "+p.source.GetTitle()+"..."))
}

// Wraps an item action handler with bounds checking.
func (p *plan) on(act func(item *migratev1.Item) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if item := p.at(i); item != nil {
			return act(item)
		}
		return nil
	}
}

// at returns the item on row i, or nil when i is out of bounds.
func (p *plan) at(i int) *migratev1.Item {
	items := p.planned.GetItems()
	if i < 0 || i >= len(items) {
		return nil
	}
	return items[i]
}

// kindTitle returns the title for a kind, or the kind ID when the plan does not list that kind
func (p *plan) kindTitle(id string) string {
	for _, kind := range p.planned.GetKinds() {
		if kind.GetId() == id {
			return kind.GetTitle()
		}
	}
	return id
}

// load refreshes the plan using the current ask.
func (p *plan) load(busy string) tea.Cmd {
	p.hub.Busy(busy)
	request := &migratev1.PlanRequest{Profile: p.profile, Ask: p.ask}
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		planned, err := p.service.Plan(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			p.loaded, p.err = true, err
			p.hub.Quiet()
			if err == nil {
				p.planned = planned
			}
			p.list.Refresh()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// cells lays out the items: whether each item comes, its title, its content, and the outcome for the item
func (p *plan) cells() [][]string {
	t := p.kit.Env.Theme
	var cells [][]string
	for _, item := range p.planned.GetItems() {
		cells = append(cells, []string{p.mark(item), item.GetTitle(), render.Dim(item.GetShown(), t), p.fate(item)})
	}
	return cells
}

// Returns the status glyph for an item.
func (p *plan) mark(item *migratev1.Item) string {
	t := p.kit.Env.Theme
	switch {
	case item.GetState() == migratev1.State_STATE_REFUSED:
		return render.Bad(t.Glyphs.Fail, t)
	case item.GetComes():
		return render.Good(t.Glyphs.Check, t)
	case item.GetState() == migratev1.State_STATE_SAME || item.GetAgain() == migratev1.Again_AGAIN_UNCHANGED:
		return render.Dim("=", t)
	case item.GetState() == migratev1.State_STATE_DIFFERS || item.GetAgain() == migratev1.Again_AGAIN_EDITED:
		return render.Warm(t.Glyphs.Warn, t)
	}
	return render.Dim(t.Glyphs.Hollow, t)
}

// fate returns a brief outcome label for an item, colored by status.
func (p *plan) fate(item *migratev1.Item) string {
	t := p.kit.Env.Theme
	switch {
	case item.GetState() == migratev1.State_STATE_REFUSED:
		return render.Bad("Blocked", t)
	case item.GetAgain() == migratev1.Again_AGAIN_UNCHANGED:
		return render.Dim("Imported, unchanged", t)
	case item.GetState() == migratev1.State_STATE_SAME:
		return render.Dim("Already present", t)
	case item.GetComes() && item.GetAgain() == migratev1.Again_AGAIN_CHANGED:
		return render.Good("Updated upstream", t)
	case item.GetComes() && item.GetState() == migratev1.State_STATE_DIFFERS:
		return render.Warm(settledAction(item.GetSettle()), t)
	case item.GetComes():
		return render.Good("Will import", t)
	case item.GetAgain() == migratev1.Again_AGAIN_EDITED:
		return render.Warm("Edited locally, kept", t)
	case item.GetState() == migratev1.State_STATE_DIFFERS:
		return render.Warm("Conflict, kept local", t)
	case item.GetSecret() && !p.ask.GetKeys():
		return render.Dim("Secret, skipped", t)
	}
	return render.Dim("Skipped", t)
}

// settledAction returns a short label describing a conflict resolution action.
func settledAction(settle string) string {
	switch settle {
	case "replace":
		return "Overwrites local"
	case "rename":
		return "Imports alongside"
	case "merge":
		return "Merges into local"
	}
	return "Keeps local"
}

// settled returns the display label for a conflict resolution strategy.
func settled(settle string) string {
	switch settle {
	case "replace":
		return "overwrite"
	case "rename":
		return "rename"
	case "merge":
		return "merge"
	}
	return "keep"
}

// detail returns explanatory lines for the selected item.
func (p *plan) detail(item *migratev1.Item) []string {
	t := p.kit.Env.Theme
	var lines []string
	switch {
	case item.GetState() == migratev1.State_STATE_REFUSED:
		lines = append(lines, render.Bad(item.GetWhy(), t))
	case item.GetDoes() != "":
		lines = append(lines, item.GetDoes()+".")
	}
	switch item.GetAgain() {
	case migratev1.Again_AGAIN_UNCHANGED:
		lines = append(lines, render.Dim("Previously imported and unchanged at the source.", t))
	case migratev1.Again_AGAIN_CHANGED:
		lines = append(lines, "Previously imported, updated at the source, and untouched locally; will re-import.")
	case migratev1.Again_AGAIN_EDITED:
		lines = append(lines, render.Warm("Previously imported and modified in both places. Local version is kept unless overridden.", t))
	case migratev1.Again_AGAIN_DROPPED:
		lines = append(lines, render.Dim("Skipped during the previous import.", t))
	}
	if item.GetNote() != "" {
		lines = append(lines, render.Dim(item.GetNote(), t))
	}
	if item.GetAsk() != "" {
		lines = append(lines, render.Warm(item.GetAsk(), t), "Must be selected manually to import.")
	}
	if item.GetSecret() {
		lines = append(lines, render.Dim("Contains a secret. Saved to the profile's .env instead of settings.", t))
	}
	return lines
}

// facts returns metadata fields for the selected item.
func (p *plan) facts(item *migratev1.Item) []render.Fact {
	t := p.kit.Env.Theme
	held, settle, part := "", "", ""
	if item.GetHeld() != "" && item.GetState() == migratev1.State_STATE_DIFFERS {
		held = render.Warm(item.GetHeld(), t)
	}
	if settles := item.GetSettles(); len(settles) > 0 {
		var words []string
		for _, each := range append([]string{"keep"}, settles...) {
			words = append(words, settled(each))
		}
		settle = strs.Capital(strs.Or(words))
	}
	if id := item.GetOptionId(); id != "" {
		part = p.optionTitle(id)
	}
	return []render.Fact{{Label: "From", Value: item.GetFrom()}, {Label: "To", Value: item.GetTo()},
		{Label: "Current value", Value: held}, {Label: "Resolve with", Value: settle}, {Label: "Category", Value: part},
		{Label: "Notes", Value: strings.Join(p.planned.GetNotes(), "\n")},
		{Label: "Not imported", Value: strings.Join(p.planned.GetLeft(), "\n")}}
}

// optionTitle returns a source option's title, or its id when it has no title.
func (p *plan) optionTitle(id string) string {
	for _, option := range p.source.GetOptions() {
		if option.GetId() == id {
			return option.GetTitle()
		}
	}
	return id
}

// introFacts returns the source and destination header fields, populated before loading finishes.
func (p *plan) introFacts() []render.Fact {
	where := p.source.GetTitle()
	if raw := strings.TrimSpace(p.ask.GetPlace()); raw != "" {
		where = filepath.Clean(raw)
	}
	into := cmp.Or(p.ask.GetInto(), p.profile, "This profile")
	if p.planned != nil {
		into = p.planned.GetProfile()
		if p.planned.GetMade() {
			into += ", a new profile"
		}
		where = p.planned.GetPlace().GetLabel()
		if path := strings.TrimSpace(p.planned.GetPlace().GetPath()); path != "" {
			where = filepath.Clean(path)
		}
	}
	return []render.Fact{{Label: "From", Value: cmp.Or(where, p.source.GetTitle())}, {Label: "Into", Value: cmp.Or(into, "This profile")}}
}

// status formats the footer summary of queued, conflicting, and blocked items.
func (p *plan) status() string {
	comes, conflicts, refused := 0, 0, 0
	for _, item := range p.planned.GetItems() {
		switch {
		case item.GetComes():
			comes++
		case item.GetState() == migratev1.State_STATE_REFUSED:
			refused++
		case item.GetState() == migratev1.State_STATE_DIFFERS || item.GetAgain() == migratev1.Again_AGAIN_EDITED:
			conflicts++
		}
	}
	parts := []string{strs.Number(float64(comes)) + " to import"}
	if conflicts > 0 {
		parts = append(parts, strs.Count(conflicts, "conflict"))
	}
	if refused > 0 {
		parts = append(parts, strs.Number(float64(refused))+" blocked")
	}
	if p.ask.GetKeys() {
		parts = append(parts, "keys included")
	}
	return strings.Join(parts, " · ")
}

// take toggles whether an item is imported, selecting the default conflict resolution when enabling a conflict.
func (p *plan) take(item *migratev1.Item) tea.Cmd {
	if item.GetState() == migratev1.State_STATE_REFUSED {
		return p.hub.Say(item.GetWhy(), cards.NoteInfo)
	}
	settle := item.GetSettle()
	take := !item.GetComes()
	// Choose the first offered resolution when enabling a conflicting item.
	if take && (item.GetState() == migratev1.State_STATE_DIFFERS || item.GetAgain() == migratev1.Again_AGAIN_EDITED) &&
		(settle == "" || settle == "keep") {
		settle = "replace"
		if len(item.GetSettles()) > 0 {
			settle = item.GetSettles()[0]
		}
	}
	if take && item.GetSecret() && !p.ask.GetKeys() {
		p.ask.Keys = true
	}
	p.ask.Choices[item.GetKey()] = &migratev1.Choice{Take: take, Settle: settle}
	return p.load("Planning...")
}

// settle moves the current item's conflict to the next resolution.
func (p *plan) settle(item *migratev1.Item) tea.Cmd {
	ways := append([]string{"keep"}, item.GetSettles()...)
	if len(ways) == 1 {
		return p.hub.Say("This item has no conflict to resolve.", cards.NoteInfo)
	}
	at := slices.Index(ways, item.GetSettle())
	next := ways[(at+1)%len(ways)]
	p.ask.Choices[item.GetKey()] = &migratev1.Choice{Take: next != "keep", Settle: next}
	return p.load("Planning...")
}

// part toggles the entire option category containing the current item.
func (p *plan) part(item *migratev1.Item) tea.Cmd {
	id := item.GetOptionId()
	if id == "" {
		return p.hub.Say("This item does not belong to a toggleable category.", cards.NoteInfo)
	}
	taken := slices.Contains(p.ask.GetWith(), id) || !slices.Contains(p.ask.GetWithout(), id) && !p.optionOff(id)
	p.ask.With = slices.DeleteFunc(p.ask.GetWith(), func(each string) bool { return each == id })
	p.ask.Without = slices.DeleteFunc(p.ask.GetWithout(), func(each string) bool { return each == id })
	if taken {
		p.ask.Without = append(p.ask.Without, id)
	} else {
		p.ask.With = append(p.ask.With, id)
	}
	// Clear per-item overrides in this category when toggling the category.
	for _, other := range p.planned.GetItems() {
		if other.GetOptionId() == id {
			delete(p.ask.Choices, other.GetKey())
		}
	}
	return p.load("Planning...")
}

// optionOff reports whether option id is disabled by default.
func (p *plan) optionOff(id string) bool {
	for _, option := range p.source.GetOptions() {
		if option.GetId() == id {
			return option.GetOff()
		}
	}
	return false
}

// Prompts for a target profile name (leave empty to use the active profile).
func (p *plan) into() tea.Cmd {
	field := cards.Field{ID: "into", Label: "Profile", Value: p.ask.GetInto(),
		Help: "A new profile for the import. It does not copy keys from this profile."}
	return p.kit.AskAny(p.hub, "Destination", field, "Plan", func(name string) tea.Cmd {
		p.ask.Into = strings.TrimSpace(name)
		return p.load("Planning...")
	})
}

// Prompts for a source-specific configuration field.
func (p *plan) value() tea.Cmd {
	fields := p.source.GetFields()
	if len(fields) == 0 {
		return p.hub.Say(p.source.GetTitle()+" does not accept a value.", cards.NoteInfo)
	}
	ask := func(field *migratev1.Field) tea.Cmd {
		input := cards.Field{ID: field.GetName(), Label: field.GetTitle(), Help: field.GetAbout(), Value: p.ask.GetValues()[field.GetName()]}
		if field.GetFolder() {
			input.Path = cards.PathFolder
		}
		return p.kit.AskAny(p.hub, field.GetTitle(), input, "Plan", func(text string) tea.Cmd {
			if p.ask.Values == nil {
				p.ask.Values = map[string]string{}
			}
			p.ask.Values[field.GetName()] = strings.TrimSpace(text)
			return p.load("Planning...")
		})
	}
	if len(fields) == 1 {
		return ask(fields[0])
	}
	var choices []tui.Choice
	for _, field := range fields {
		choices = append(choices, tui.Choice{ID: field.GetName(), Title: field.GetTitle(), Detail: field.GetAbout()})
	}
	return p.kit.Pick(p.hub, "Select field", "Set", choices, "", func(choice tui.Choice) tea.Cmd {
		for _, field := range fields {
			if field.GetName() == choice.ID {
				return ask(field)
			}
		}
		return nil
	})
}

// run imports the selected items on a job page after confirmation.
func (p *plan) run() tea.Cmd {
	if p.planned == nil {
		return nil
	}
	comes := 0
	for _, item := range p.planned.GetItems() {
		if item.GetComes() {
			comes++
		}
	}
	if comes == 0 {
		return p.hub.Say("No items are selected for import. Use take to select items.", cards.NoteInfo)
	}
	question := fmt.Sprintf("Import %s from %s?", strs.Count(comes, "item"), p.source.GetTitle())
	if len(p.planned.GetRunning()) > 0 {
		question = p.source.GetTitle() + " is running. Import anyway?"
	}
	digest := p.planned.GetDigest()
	ended := func() tea.Cmd { return tea.Batch(p.load("Refreshing plan..."), p.ended()) }
	// Clones ask and executes the import, offering a force-retry action if the source app starts running.
	var bring func(anyway bool) tea.Cmd
	bring = func(anyway bool) tea.Cmd {
		p.ask.Anyway = anyway
		request := &migratev1.ApplyRequest{Profile: p.profile, Ask: proto.Clone(p.ask).(*migratev1.Ask), Digest: digest}
		var again func() tea.Cmd
		if !anyway {
			again = func() tea.Cmd { return bring(true) }
		}
		return run(p.kit, p.hub, "Import "+p.source.GetTitle(), func() (receiver, error) {
			return p.service.Apply(p.kit.Env.Ctx, request)
		}, ended, again)
	}
	p.list.Confirm(cards.Question{Text: question, Verb: "Import"}, func() tea.Cmd { return bring(len(p.planned.GetRunning()) > 0) })
	return nil
}

// receiver is the progress stream from an import, a repeat import, or an undo.
type receiver interface {
	Receive() (*migratev1.ApplyResponse, error)
	Close() error
}

// run streams an import, re-import, or undo operation into a job view, offering a force-retry option if blocked.
func run(kit *tui.Kit, hub *cards.Hub, title string, start func() (receiver, error), ended, anyway func() tea.Cmd) tea.Cmd {
	return kit.Job(hub, title, func(out tui.Output) tui.Outcome {
		out.Status("Starting")
		stream, err := start()
		if err != nil {
			return busy(tui.Outcome{Err: err}, anyway)
		}
		defer stream.Close()
		var result *migratev1.Result
		outcome := tui.Stream(stream.Receive, func(event *migratev1.ApplyResponse, outcome *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *migratev1.ApplyResponse_Line:
				out.Line(kind.Line, tui.ToneStep)
			case *migratev1.ApplyResponse_Outcome:
				if kind.Outcome.GetFailed() {
					out.Line(kind.Outcome.GetTitle()+": "+kind.Outcome.GetSaid(), tui.ToneBad)
					outcome.Problems = true
				} else {
					out.Line(kind.Outcome.GetTitle()+": "+kind.Outcome.GetSaid(), tui.ToneGood)
				}
			case *migratev1.ApplyResponse_Result:
				result = kind.Result
			}
		})
		if outcome.Err == nil && result == nil {
			outcome.Err = errors.New("The operation ended without returning a result.")
		}
		if result == nil {
			return busy(outcome, anyway)
		}
		switch {
		case result.GetDone()+result.GetFailed() == 0:
			outcome.Note, outcome.Info = "Nothing needed to change.", true
		case result.GetFailed() > 0:
			outcome.Note = fmt.Sprintf("%s done, %d failed.", strs.Count(int(result.GetDone()), "item"), result.GetFailed())
		default:
			outcome.Note = strs.Count(int(result.GetDone()), "item") + " done."
		}
		if snapshot := result.GetSnapshot(); snapshot != "" {
			out.Line("Pre-import snapshot created: "+snapshot+".", tui.ToneDim)
		}
		if folder := result.GetFolder(); folder != "" {
			out.Line("Import report and saved files are in "+filepath.Clean(folder)+".", tui.ToneDim)
			outcome.Made, outcome.MadeWhat = folder, "Folder"
		}
		return outcome
	}, ended)
}

// busy attaches a force-continue action when the operation was aborted because the source app is running.
func busy(outcome tui.Outcome, anyway func() tea.Cmd) tui.Outcome {
	if anyway != nil && connect.CodeOf(outcome.Err) == connect.CodeAborted {
		outcome.Next = &tui.Next{Label: "continue", Run: anyway}
	}
	return outcome
}
