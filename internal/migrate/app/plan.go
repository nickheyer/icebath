package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	migratev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/migrate/v1/migratev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Page of what bringing in one program would do: every thing it holds grouped by kind, each with where it comes from and where it goes,
// taken or left, and its conflict settled, which the person changes before bringing it in
type plan struct {
	kit     *tui.Kit
	service migratev1connect.MigrateServiceClient
	profile string
	hub     *cards.Hub
	source  *migratev1.Source
	// What the person asked so far, as they settled it
	ask *migratev1.Ask
	// Runs once an import ended, to read the programs again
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
		Columns: []render.Column{{}, {Max: 30}, {Flex: 1}, {Max: 34}},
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
		Intro:  p.intro,
		Status: p.status,
		Banner: func() string {
			if p.err != nil {
				return render.Bad(tui.Reason(p.err), p.kit.Env.Theme)
			}
			return ""
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "It holds nothing icebath can bring in.") },
		Free:  map[string]bool{"migrate.keys": true, "migrate.into": true, "migrate.value": true, "migrate.run": true, "hub.refresh": true},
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
			return append(hints, wm.Hint{Action: "migrate.run", Label: "bring in"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"migrate.take":   p.on(p.take),
			"migrate.settle": p.on(p.settle),
			"migrate.part":   p.on(p.part),
			"migrate.keys": func(*cards.List, int) tea.Cmd {
				p.ask.Keys = !p.ask.GetKeys()
				return p.load("Planning…")
			},
			"migrate.into":  func(*cards.List, int) tea.Cmd { return p.into() },
			"migrate.value": func(*cards.List, int) tea.Cmd { return p.value() },
			"migrate.run":   func(*cards.List, int) tea.Cmd { return p.run() },
			"hub.refresh":   func(*cards.List, int) tea.Cmd { return p.load("Reading it again…") },
		},
	})
	p.list.ToggleDetail()
	return tea.Batch(p.hub.Push(p.list), p.load("Reading "+p.source.GetTitle()+"…"))
}

// An action on the item under the cursor
func (p *plan) on(act func(item *migratev1.Item) tea.Cmd) func(*cards.List, int) tea.Cmd {
	return func(_ *cards.List, i int) tea.Cmd {
		if item := p.at(i); item != nil {
			return act(item)
		}
		return nil
	}
}

// Item on row i, nil for none
func (p *plan) at(i int) *migratev1.Item {
	items := p.planned.GetItems()
	if i < 0 || i >= len(items) {
		return nil
	}
	return items[i]
}

// Title of a kind, its id for one the plan did not list
func (p *plan) kindTitle(id string) string {
	for _, kind := range p.planned.GetKinds() {
		if kind.GetId() == id {
			return kind.GetTitle()
		}
	}
	return id
}

// Plans again with the ask as it stands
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
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}

// Lays out the items: whether it comes, what it is, what it holds, and what becomes of it
func (p *plan) cells() [][]string {
	t := p.kit.Env.Theme
	var cells [][]string
	for _, item := range p.planned.GetItems() {
		cells = append(cells, []string{p.mark(item), item.GetTitle(), render.Dim(item.GetShown(), t), p.fate(item)})
	}
	return cells
}

// Marks an item as taken, left, held already, a conflict, or one that can't come
func (p *plan) mark(item *migratev1.Item) string {
	t := p.kit.Env.Theme
	switch {
	case item.GetState() == migratev1.State_STATE_REFUSED:
		return render.Bad("✗", t)
	case item.GetComes():
		return render.Good(t.Glyphs.Check, t)
	case item.GetState() == migratev1.State_STATE_SAME || item.GetAgain() == migratev1.Again_AGAIN_UNCHANGED:
		return render.Dim("=", t)
	case item.GetState() == migratev1.State_STATE_DIFFERS || item.GetAgain() == migratev1.Again_AGAIN_EDITED:
		return render.Warm("⚠", t)
	}
	return render.Dim(t.Glyphs.Hollow, t)
}

// What becomes of an item, in a few words in their color
func (p *plan) fate(item *migratev1.Item) string {
	t := p.kit.Env.Theme
	switch {
	case item.GetState() == migratev1.State_STATE_REFUSED:
		return render.Bad("Can't come", t)
	case item.GetAgain() == migratev1.Again_AGAIN_UNCHANGED:
		return render.Dim("Brought in, unchanged", t)
	case item.GetState() == migratev1.State_STATE_SAME:
		return render.Dim("Held already", t)
	case item.GetComes() && item.GetAgain() == migratev1.Again_AGAIN_CHANGED:
		return render.Good("Changed there, comes again", t)
	case item.GetComes() && item.GetState() == migratev1.State_STATE_DIFFERS:
		return render.Warm(settled(item.GetSettle())+" what is here", t)
	case item.GetComes():
		return render.Good("Comes in", t)
	case item.GetAgain() == migratev1.Again_AGAIN_EDITED:
		return render.Warm("Changed here, kept", t)
	case item.GetState() == migratev1.State_STATE_DIFFERS:
		return render.Warm("Differs, kept as here", t)
	case item.GetSecret() && !p.ask.GetKeys():
		return render.Dim("A key, left", t)
	}
	return render.Dim("Left", t)
}

// Words of a way a conflict is settled
func settled(settle string) string {
	switch settle {
	case "replace":
		return "Replaces"
	case "rename":
		return "Comes beside"
	case "merge":
		return "Adds to"
	}
	return "Keeps"
}

// Lines under the rows about the item in hand
func (p *plan) detail(item *migratev1.Item) []string {
	t := p.kit.Env.Theme
	lines := []string{item.GetTitle() + ": " + item.GetShown()}
	if item.GetFrom() != "" {
		lines = append(lines, render.Dim("From "+item.GetFrom(), t))
	}
	if item.GetTo() != "" {
		lines = append(lines, render.Dim("To "+item.GetTo(), t))
	}
	switch {
	case item.GetState() == migratev1.State_STATE_REFUSED:
		lines = append(lines, render.Bad(item.GetWhy(), t))
	case item.GetDoes() != "":
		lines = append(lines, item.GetDoes()+".")
	}
	if held := item.GetHeld(); held != "" && item.GetState() == migratev1.State_STATE_DIFFERS {
		lines = append(lines, render.Warm("This profile holds: "+held+".", t))
	}
	switch item.GetAgain() {
	case migratev1.Again_AGAIN_UNCHANGED:
		lines = append(lines, render.Dim("It came with an earlier import and is the same there since.", t))
	case migratev1.Again_AGAIN_CHANGED:
		lines = append(lines, "It came with an earlier import, changed there since and is untouched here, so it comes again.")
	case migratev1.Again_AGAIN_EDITED:
		lines = append(lines, render.Warm("It came with an earlier import and changed both there and here since; what is here stays unless you "+
			"settle it otherwise.", t))
	case migratev1.Again_AGAIN_DROPPED:
		lines = append(lines, render.Dim("You left it last time.", t))
	}
	if settles := item.GetSettles(); len(settles) > 0 {
		var words []string
		for _, settle := range append([]string{"keep"}, settles...) {
			words = append(words, strings.ToLower(settled(settle)))
		}
		lines = append(lines, render.Dim("A conflict "+p.kit.Env.Keys.Display("migrate.settle")+" settles: "+strs.Or(words)+".", t))
	}
	if item.GetNote() != "" {
		lines = append(lines, render.Dim(item.GetNote(), t))
	}
	if item.GetAsk() != "" {
		lines = append(lines, render.Warm(item.GetAsk(), t), "It comes only when you take it with "+p.kit.Env.Keys.Display("migrate.take")+".")
	}
	if item.GetSecret() {
		lines = append(lines, render.Dim("It holds a key, which goes into the profile's .env, never into a settings file.", t))
	}
	if part := item.GetOptionId(); part != "" {
		lines = append(lines, render.Dim("Part of "+p.optionTitle(part)+".", t))
	}
	return lines
}

// Title of an option of the source, its id for none
func (p *plan) optionTitle(id string) string {
	for _, option := range p.source.GetOptions() {
		if option.GetId() == id {
			return option.GetTitle()
		}
	}
	return id
}

// Lines above the rows: where it comes from, where it goes, what is running, and what to know
func (p *plan) intro() []string {
	t := p.kit.Env.Theme
	if p.planned == nil {
		return nil
	}
	into := p.planned.GetProfile()
	if p.planned.GetMade() {
		into += ", a profile made for it"
	}
	where := p.planned.GetPlace().GetLabel()
	if path := p.planned.GetPlace().GetPath(); path != "" {
		where = fsx.Tilde(path)
	}
	lines := []string{fmt.Sprintf("From %s into %s. Nothing changes until you bring it in with %s.", where, into,
		p.kit.Env.Keys.Display("migrate.run"))}
	if running := p.planned.GetRunning(); len(running) > 0 {
		lines = append(lines, render.Warm(p.source.GetTitle()+" is running: "+strings.Join(running, "; ")+". Stop it before bringing it in.", t))
	}
	for _, note := range p.planned.GetNotes() {
		lines = append(lines, render.Dim(note, t))
	}
	for _, left := range p.planned.GetLeft() {
		lines = append(lines, render.Dim("No place in icebath: "+left, t))
	}
	return lines
}

// Trailer of the frame: how many things come, are left, conflict and can't come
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
	parts := []string{strs.Number(float64(comes)) + " to bring in"}
	if conflicts > 0 {
		parts = append(parts, strs.Count(conflicts, "conflict"))
	}
	if refused > 0 {
		parts = append(parts, strs.Number(float64(refused))+" can't come")
	}
	if p.ask.GetKeys() {
		parts = append(parts, "keys come")
	}
	return strings.Join(parts, " · ")
}

// Takes or leaves one thing, its conflict settled as it stands
func (p *plan) take(item *migratev1.Item) tea.Cmd {
	if item.GetState() == migratev1.State_STATE_REFUSED {
		return p.hub.Say(item.GetWhy(), cards.NoteInfo)
	}
	settle := item.GetSettle()
	take := !item.GetComes()
	// A conflict taken comes over what is here, the first way the feature offers, unless it was settled another way already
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
	return p.load("Planning…")
}

// Moves the conflict in hand on to the next way it may be settled
func (p *plan) settle(item *migratev1.Item) tea.Cmd {
	ways := append([]string{"keep"}, item.GetSettles()...)
	if len(ways) == 1 {
		return p.hub.Say("It holds no conflict to settle.", cards.NoteInfo)
	}
	at := slices.Index(ways, item.GetSettle())
	next := ways[(at+1)%len(ways)]
	p.ask.Choices[item.GetKey()] = &migratev1.Choice{Take: next != "keep", Settle: next}
	return p.load("Planning…")
}

// Takes or leaves the whole part the thing in hand belongs to
func (p *plan) part(item *migratev1.Item) tea.Cmd {
	id := item.GetOptionId()
	if id == "" {
		return p.hub.Say("It belongs to no part of its own.", cards.NoteInfo)
	}
	taken := slices.Contains(p.ask.GetWith(), id) || !slices.Contains(p.ask.GetWithout(), id) && !p.optionOff(id)
	p.ask.With = slices.DeleteFunc(p.ask.GetWith(), func(each string) bool { return each == id })
	p.ask.Without = slices.DeleteFunc(p.ask.GetWithout(), func(each string) bool { return each == id })
	if taken {
		p.ask.Without = append(p.ask.Without, id)
	} else {
		p.ask.With = append(p.ask.With, id)
	}
	// What the person chose of single things of the part gives way to the part as a whole
	for _, other := range p.planned.GetItems() {
		if other.GetOptionId() == id {
			delete(p.ask.Choices, other.GetKey())
		}
	}
	return p.load("Planning…")
}

// Whether an option of the source is left unless taken
func (p *plan) optionOff(id string) bool {
	for _, option := range p.source.GetOptions() {
		if option.GetId() == id {
			return option.GetOff()
		}
	}
	return false
}

// Asks for a profile made for the setup, or none to bring it into this one
func (p *plan) into() tea.Cmd {
	field := cards.Field{ID: "into", Label: "Profile", Value: p.ask.GetInto(),
		Help: "A new profile made for it, which takes no key of this one. Leave it empty to bring it into this profile."}
	return p.kit.AskAny(p.hub, "Bring it into", field, "Plan", func(name string) tea.Cmd {
		p.ask.Into = strings.TrimSpace(name)
		return p.load("Planning…")
	})
}

// Asks for a value the program takes, the one picked when it takes several
func (p *plan) value() tea.Cmd {
	fields := p.source.GetFields()
	if len(fields) == 0 {
		return p.hub.Say(p.source.GetTitle()+" takes no value.", cards.NoteInfo)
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
			return p.load("Planning…")
		})
	}
	if len(fields) == 1 {
		return ask(fields[0])
	}
	var choices []tui.Choice
	for _, field := range fields {
		choices = append(choices, tui.Choice{ID: field.GetName(), Title: field.GetTitle(), Detail: field.GetAbout()})
	}
	return p.kit.Pick(p.hub, "Value to give", "Give", choices, "", func(choice tui.Choice) tea.Cmd {
		for _, field := range fields {
			if field.GetName() == choice.ID {
				return ask(field)
			}
		}
		return nil
	})
}

// Brings in what the plan takes, once the person said so, on a job page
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
		return p.hub.Say("The plan takes nothing in. Take what should come with "+p.kit.Env.Keys.Display("migrate.take")+".", cards.NoteInfo)
	}
	question := fmt.Sprintf("Bring in %s of %s?", strs.Count(comes, "thing"), p.source.GetTitle())
	if len(p.planned.GetRunning()) > 0 {
		question = p.source.GetTitle() + " is running. Bring it in anyway?"
	}
	digest := p.planned.GetDigest()
	ended := func() tea.Cmd { return tea.Batch(p.load("Reading it again…"), p.ended()) }
	// The import as asked, past the program running when anyway says so; one the program refused, as it started since the plan was read,
	// offers to go on anyway. The job reads its own copy of the ask, which the page goes on changing
	var bring func(anyway bool) tea.Cmd
	bring = func(anyway bool) tea.Cmd {
		p.ask.Anyway = anyway
		request := &migratev1.ApplyRequest{Profile: p.profile, Ask: proto.Clone(p.ask).(*migratev1.Ask), Digest: digest}
		var again func() tea.Cmd
		if !anyway {
			again = func() tea.Cmd { return bring(true) }
		}
		return run(p.kit, p.hub, "Bring in "+p.source.GetTitle(), func() (receiver, error) {
			return p.service.Apply(p.kit.Env.Ctx, request)
		}, ended, again)
	}
	p.list.Confirm(cards.Question{Text: question, Verb: "Bring in"}, func() tea.Cmd { return bring(len(p.planned.GetRunning()) > 0) })
	return nil
}

// What an import, a later one or an undo says as it goes
type receiver interface {
	Receive() (*migratev1.ApplyResponse, error)
	Close() error
}

// Runs an import, a later one or an undo on a job page: each step and each thing as it comes, then what it came to. One refused because
// the program runs offers to go on anyway, as anyway starts it, when anyway is given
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
					out.Line("✗ "+kind.Outcome.GetTitle()+": "+kind.Outcome.GetSaid(), tui.ToneBad)
					outcome.Problems = true
				} else {
					out.Line("✓ "+kind.Outcome.GetTitle()+": "+kind.Outcome.GetSaid(), tui.ToneGood)
				}
			case *migratev1.ApplyResponse_Result:
				result = kind.Result
			}
		})
		if outcome.Err == nil && result == nil {
			outcome.Err = errors.New("It stopped without saying how it went.")
		}
		if result == nil {
			return busy(outcome, anyway)
		}
		switch {
		case result.GetDone()+result.GetFailed() == 0:
			outcome.Note, outcome.Info = "Nothing needed to change.", true
		case result.GetFailed() > 0:
			outcome.Note = fmt.Sprintf("%s done, %d failed.", strs.Count(int(result.GetDone()), "thing"), result.GetFailed())
		default:
			outcome.Note = strs.Count(int(result.GetDone()), "thing") + " done."
		}
		if snapshot := result.GetSnapshot(); snapshot != "" {
			out.Line("A snapshot of every profile was taken first: "+snapshot+".", tui.ToneDim)
		}
		if folder := result.GetFolder(); folder != "" {
			out.Line("The account and what was kept for you are in "+fsx.Tilde(folder)+".", tui.ToneDim)
			outcome.Made, outcome.MadeWhat = folder, "Folder"
		}
		return outcome
	}, ended)
}

// The outcome of a job, offering to go on anyway when the service refused it because the program runs and anyway can start it so
func busy(outcome tui.Outcome, anyway func() tea.Cmd) tui.Outcome {
	if anyway != nil && connect.CodeOf(outcome.Err) == connect.CodeAborted {
		outcome.Next = &tui.Next{Label: "go on anyway", Run: anyway}
	}
	return outcome
}
