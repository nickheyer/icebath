package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	approvalsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/approvals/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Default parameters matching server defaults for scanning approval history.
const (
	readDays   = 90
	readLeast  = 2
	readAtMost = 20
)

// reading defines one editable suggestion query parameter and its current value (0 leaves optional fields unset).
type reading struct {
	title, about, help string
	least              int
	value              *int
	said               func(n int) string
	empty              bool
}

// suggest renders frequently approved commands sorted by count, with Enter allowing the selection and editable query parameters below.
func (p *page) suggest() tea.Cmd {
	t := p.kit.Env.Theme
	days, least, most := readDays, readLeast, readAtMost
	readings := []reading{
		{"History", "How far back to scan past approvals.", "Number of days; leave blank to scan all history.", 1, &days,
			func(n int) string { return strs.Count(n, "day") }, true},
		{"Threshold", "Minimum user approvals before suggesting a command.", "A number of times.", 1, &least,
			func(n int) string { return strs.Count(n, "approval") }, false},
		{"Limit", "Maximum commands to suggest at once.", "A number of commands.", 1, &most,
			func(n int) string { return strs.Count(n, "suggestion") }, false},
	}
	var (
		result *approvalsv1.SuggestResponse
		loaded bool
		err    error
		list   *cards.List
		// asked tracks requests started, heard tracks the latest completed request, and told is the active hub request (0 when idle).
		asked, heard, told uint64
		// note holds the active busy status token until told completes.
		note int
	)
	proposals := func() []*approvalsv1.Proposal { return result.GetProposals() }
	at := func(i int) *approvalsv1.Proposal {
		if i < 0 || i >= len(proposals()) {
			return nil
		}
		return proposals()[i]
	}
	option := func(i int) *reading {
		if i -= len(proposals()); i < 0 || i >= len(readings) {
			return nil
		}
		return &readings[i]
	}
	// read fetches suggestions for the active query parameters, discarding stale responses after newer requests.
	read := func() tea.Cmd {
		asked++
		ask := asked
		d := int32(days)
		request := &approvalsv1.SuggestRequest{Profile: p.profile, Days: &d, MinCount: int32(least), Limit: int32(most)}
		return tui.Async(func() func() tea.Cmd {
			response, failure := p.service.Suggest(p.kit.Env.Ctx, request)
			return func() tea.Cmd {
				// End only this refresh's busy indicator without clearing newer unrelated status notes.
				if told > 0 && ask >= told {
					told = 0
					p.hub.Over(note)
				}
				if ask <= heard {
					return nil
				}
				heard = ask
				result, err, loaded = response, failure, true
				list.Refresh()
				switch {
				case err != nil:
					return p.hub.Fail("Could not load approval history: " + strings.TrimSuffix(lang.Reason(err), ".") + ".")
				case len(proposals()) > 0:
					return nil
				case days == 0:
					return p.hub.Say("No commands have enough approvals to suggest.", cards.NoteInfo)
				}
				return p.hub.Say("No commands in the last "+strs.Count(days, "day")+" have enough approvals to suggest.", cards.NoteInfo)
			}
		})
	}
	// load refreshes suggestions on user request while showing a busy indicator over the existing list.
	load := func() tea.Cmd {
		note = p.hub.Busy("Scanning approval history...")
		cmd := read()
		told = asked
		return cmd
	}
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Suggest",
		Glyph:   t.Glyphs.Settings,
		Key:     "approvals:suggest",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"Frequently approved commands you can allow without approval."}
		},
		Columns: []render.Column{{}, {Flex: 1}},
		// Wait for the initial load before rendering rows; detail panes render full unmasked example lists.
		Rows: func() [][]string {
			if !loaded {
				return nil
			}
			rows := make([][]string, 0, len(proposals())+len(readings))
			for _, proposal := range proposals() {
				rows = append(rows, []string{proposal.GetPattern(), render.Dim("Approved "+strs.Count(int(proposal.GetCount()), "time"), t)})
			}
			for _, r := range readings {
				// Render unset optional parameters as blank.
				said := ""
				if !r.empty || *r.value != 0 {
					said = r.said(*r.value)
				}
				rows = append(rows, []string{r.title, said})
			}
			return rows
		},
		Group: func(i int) string {
			if at(i) != nil {
				return "Suggestions"
			}
			return "History settings"
		},
		Detail: func(i int) []string {
			if r := option(i); r != nil {
				return []string{r.about}
			}
			proposal := at(i)
			if proposal == nil {
				return nil
			}
			covers := "Allowing this lets any matching command run without approval."
			examples := make([]string, len(proposal.GetExamples()))
			for i, example := range proposal.GetExamples() {
				examples[i] = render.Dim(example, t)
			}
			return render.Blocks([]string{covers}, render.Section("Approved commands", examples, t))
		},
		Facts: func(i int) []render.Fact {
			if proposal := at(i); proposal != nil {
				return []render.Fact{{Label: "Flagged as", Value: strings.Join(proposal.GetClasses(), ", ")}}
			}
			return nil
		},
		Empty: func() string { return tui.Waiting(loaded, err, "") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case option(i) != nil:
				return []wm.Hint{{Action: "hub.use", Label: "change"}}
			case at(i) != nil:
				return []wm.Hint{{Action: "hub.use", Label: "allow"}}
			}
			return nil
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if r := option(i); r != nil {
					return p.reread(r, load)
				}
				proposal := at(i)
				if proposal == nil {
					return nil
				}
				pattern := proposal.GetPattern()
				l.Confirm(cards.Question{Text: "Allow " + pattern + " without approval? Matching commands will run automatically without prompting.",
					Verb: "Allow"}, func() tea.Cmd {
					p.hub.Busy("Saving...")
					return tui.Call(p.hub, func() (*approvalsv1.AllowResponse, error) {
						return p.service.Allow(p.kit.Env.Ctx, &approvalsv1.AllowRequest{Profile: p.profile, Patterns: []string{pattern}})
					}, func(response *approvalsv1.AllowResponse) tea.Cmd {
						if len(response.GetAdded()) == 0 {
							return p.hub.Say(pattern+" is already allowed.", cards.NoteInfo)
						}
						// Refresh suggestions under the completion notification without replacing it with another busy note.
						return tea.Batch(p.hub.Done(pattern+" now runs without asking."), read(), p.load(nil))
					})
				})
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return load() },
		},
	})
	list.ToggleDetail()
	p.views.Add(list)
	return tea.Batch(p.hub.Push(list), read())
}

// reread prompts for one query parameter value and reloads suggestions; optional fields allow empty input to mean 0.
func (p *page) reread(r *reading, load func() tea.Cmd) tea.Cmd {
	value := strconv.Itoa(*r.value)
	if r.empty && *r.value == 0 {
		value = ""
	}
	field := cards.Field{Label: r.title, Kind: cards.FieldNumber, Value: value, Select: true, Help: r.about + "\n" + r.help,
		Check: func(typed string) string {
			if r.empty && strings.TrimSpace(typed) == "" {
				return ""
			}
			n, err := strconv.Atoi(strings.TrimSpace(typed))
			switch {
			case err != nil:
				return "Enter a whole number."
			case n < r.least:
				return "Must be at least " + strconv.Itoa(r.least) + "."
			}
			return ""
		}}
	done := func(typed string) tea.Cmd {
		// Empty input resets optional fields to 0 to scan all history.
		n, _ := strconv.Atoi(typed)
		*r.value = n
		return load()
	}
	if r.empty {
		return p.kit.AskAny(p.hub, r.title, field, "Refresh", done)
	}
	return p.kit.Ask(p.hub, r.title, field, "Refresh", done)
}
