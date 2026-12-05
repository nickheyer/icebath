package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// The page of Memory for one profile, and what every view inside it reads
type memoryPage struct {
	kit      *tui.Kit
	service  memoryv1connect.MemoryServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	root     *cards.List
	options  *configapp.Rows
	views    cards.Watched
	state    *memoryv1.StateResponse
	loaded   bool
	err      error
	// Count of the reads of the state asked for, the one whose answer was taken last, and the one the hub says it waits for, zero for none
	asked, heard, told uint64
	// Whether the next read of the state is for a user who opened the writes waiting, which marks them looked at
	looking bool
}

// Row of the first view: a file of the notes, the writes waiting, no service, a service, an option, or the row of the advanced options with
// its cells
type memoryRow struct {
	file     *memoryv1.Target
	pending  bool
	none     bool
	service  *memoryv1.Service
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

func (p *memoryPage) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	var shown []memoryRow
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Memory",
		Glyph:   t.Glyphs.Note,
		Key:     Memory,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro:   p.intro,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.rows()
			cells := make([][]string, len(shown))
			for i, r := range shown {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			switch r := shown[i]; {
			case r.file != nil, r.pending:
				return "Files"
			case r.none, r.service != nil:
				return "Service"
			}
			return "Options"
		},
		Words: func(i int) string {
			if s := shown[i].service; s != nil {
				return s.GetName() + " " + s.GetAbout()
			}
			return ""
		},
		Detail: func(i int) []string { return p.detail(shown[i], p.root.Cut(i, 2)) },
		Empty:  func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:   map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			return p.hints(shown[i])
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.file != nil:
					return p.entries(r.file.GetName())
				case r.pending:
					return p.waiting()
				case r.none:
					if p.state.GetService() == "" {
						return nil
					}
					return p.choose("")
				case r.service != nil && r.service.GetLacks() == "" && r.service.GetName() != p.state.GetService():
					return p.choose(r.service.GetName())
				case r.service != nil:
					return p.servicePage(r.service.GetName())
				case r.setting != nil:
					return p.options.Change(r.setting)
				}
				_, _, open := p.ownOptions()
				if open != nil {
					return open()
				}
				return nil
			},
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if s := shown[i].service; s != nil {
					return p.servicePage(s.GetName())
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.again() },
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Memory, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	// The option rows join the rows of the state once they are read, and the page goes where it was opened at after both
	return tea.Batch(cmd, p.load(func() tea.Cmd { return p.options.Load(func() tea.Cmd { return p.reach(target) }) }))
}

func (p *memoryPage) intro() []string {
	t := p.kit.Env.Theme
	lines := []string{"What the agent remembers between sessions. Every new session starts with its notes and what it knows about you."}
	if n := len(p.state.GetPending()); n > 0 {
		lines = append(lines, render.Warm(strs.Count(n, "change")+" to memory wait for you below.", t))
	}
	return lines
}

func (p *memoryPage) rows() []memoryRow {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []memoryRow
	for _, file := range p.state.GetTargets() {
		rows = append(rows, memoryRow{file: file})
	}
	if len(p.state.GetPending()) > 0 {
		rows = append(rows, memoryRow{pending: true})
	}
	rows = append(rows, memoryRow{none: true})
	for _, s := range p.state.GetServices() {
		rows = append(rows, memoryRow{service: s})
	}
	shown, advanced, _ := p.ownOptions()
	for _, setting := range shown {
		rows = append(rows, memoryRow{setting: setting})
	}
	if advanced != nil {
		rows = append(rows, memoryRow{advanced: true, cells: advanced})
	}
	return rows
}

// Options of the area, the services' own left to their pages, and the row of the advanced ones with what it opens. The advanced ones in
// place while they are few
func (p *memoryPage) ownOptions() (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	everyday, rare := p.options.Own(memoryconfig.Key)
	if cells, open, ok := p.options.OwnAdvanced(memoryconfig.Key); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}

func (p *memoryPage) cells(r memoryRow) []string {
	t := p.kit.Env.Theme
	switch {
	case r.file != nil:
		state := strs.Number(float64(r.file.GetUsed())) + " of " + strs.Number(float64(r.file.GetLimit())) + " characters"
		if !r.file.GetEnabled() {
			state = render.Dim("Off", t)
		}
		return []string{r.file.GetTitle(), render.Dim(t.Glyphs.Forward, t), state}
	case r.pending:
		return []string{"Waiting", render.Dim(t.Glyphs.Forward, t), render.Warm(strs.Count(len(p.state.GetPending()), "change"), t)}
	case r.none:
		return []string{"Notes alone", p.kit.Mark(true, p.state.GetService() == ""), "No memory service"}
	case r.service != nil:
		state := "Ready"
		switch {
		case r.service.GetName() == p.state.GetService() && r.service.GetLacks() != "":
			state = render.Warm("Chosen, but it can't run", t)
		case r.service.GetName() == p.state.GetService():
			state = render.Good("In use", t)
		case r.service.GetLacks() != "":
			state = render.Warm("Needs setting up", t)
		}
		return []string{r.service.GetTitle(), p.kit.Mark(true, r.service.GetName() == p.state.GetService()), state}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return r.cells
}

func (p *memoryPage) detail(r memoryRow, cut bool) []string {
	t := p.kit.Env.Theme
	switch {
	case r.file != nil:
		lines := []string{r.file.GetAbout() + ", " + strs.Count(len(r.file.GetEntries()), "entry") + "."}
		if !r.file.GetEnabled() {
			lines = append(lines, render.Dim("Off. Turn it on below to let the agent read and write it.", t))
		}
		return lines
	case r.pending:
		return []string{"Changes the agent or a review wants to make, which wait until you approve or drop them."}
	case r.none:
		return []string{"The agent keeps only its notes and what it knows about you."}
	case r.service != nil:
		lines := []string{strs.Full(r.service.GetAbout())}
		if lacks := r.service.GetLacks(); lacks != "" {
			lines = append(lines, render.Warm(lacks, t))
		}
		if n := len(r.service.GetTools()); n > 0 {
			lines = append(lines, render.Dim("Gives the agent "+strs.Count(n, "tool")+" while it is in use.", t))
		}
		return lines
	case r.setting != nil:
		return p.options.Detail(r.setting, cut)
	}
	return nil
}

func (p *memoryPage) hints(r memoryRow) []wm.Hint {
	switch {
	case r.file != nil, r.pending, r.advanced:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	case r.none && p.state.GetService() == "":
		return nil
	case r.none:
		return []wm.Hint{{Action: "hub.use", Label: "use"}}
	case r.service != nil && r.service.GetLacks() == "" && r.service.GetName() != p.state.GetService():
		return []wm.Hint{{Action: "hub.use", Label: "use"}, {Action: "hub.edit", Label: "open"}}
	case r.service != nil:
		return []wm.Hint{{Action: "hub.use", Label: "open"}}
	}
	return p.options.Hints(r.setting)
}

// Goes where the page was opened at: a file, the writes waiting, an approval or a drop of one, the approval switch, or a service's page
func (p *memoryPage) reach(target string) tea.Cmd {
	word, rest, _ := strings.Cut(strings.TrimSpace(target), " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(word) {
	case "":
		return nil
	case "notes", memory.Notes:
		return p.entries(memory.Notes)
	case memory.User, "profile":
		return p.entries(memory.User)
	case "pending", "waiting":
		return p.waiting()
	case "approve":
		return tea.Batch(p.waiting(), p.approve(rest))
	case "reject", "drop":
		return tea.Batch(p.waiting(), p.reject(rest))
	case "approval":
		switch strings.ToLower(rest) {
		case "on":
			return p.approval(true)
		case "off":
			return p.approval(false)
		}
		if setting := p.options.Setting(memoryconfig.WriteApproval); setting != nil {
			return p.options.Change(setting)
		}
		return nil
	}
	for _, s := range p.state.GetServices() {
		if strings.EqualFold(s.GetName(), target) || strings.EqualFold(s.GetTitle(), target) {
			return p.servicePage(s.GetName())
		}
	}
	p.root.Filter(target)
	return nil
}

// Reads the state, then draws every list again and runs then. An answer that comes after the answer to a read asked later is dropped, then
// still running once the state is known. The option rows are read on their own, by what changes a setting
func (p *memoryPage) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	request := &memoryv1.StateRequest{Profile: p.profile, Looked: p.looking}
	p.looking = false
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.State(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			// The note that says memory is read again goes once it answers, a note saying what came of other work meanwhile kept
			if p.told > 0 && at >= p.told {
				p.told = 0
				if p.hub.Waiting() {
					p.hub.Quiet()
				}
			}
			if at <= p.heard {
				if then == nil || err != nil || !p.loaded || p.err != nil {
					return nil
				}
				return then()
			}
			p.heard = at
			p.loaded, p.err = true, err
			if err == nil {
				p.state = response
			}
			p.views.Refresh()
			switch {
			case err != nil && p.hub.Top() != p.root:
				// The first view says why in place of its rows. A view over it has the reason under it
				return p.hub.Fail(tui.Reason(err))
			case then == nil || err != nil:
				return nil
			}
			return then()
		}
	})
}

// Reads the state and the option rows again at the user's asking, the hub saying so until the state answers
func (p *memoryPage) again() tea.Cmd {
	p.hub.Busy("Reading memory again...")
	cmd := p.load(nil)
	p.told = p.asked
	return tea.Batch(cmd, p.options.Load(nil))
}

func (p *memoryPage) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

func (p *memoryPage) file(name string) *memoryv1.Target {
	for _, file := range p.state.GetTargets() {
		if file.GetName() == name {
			return file
		}
	}
	return nil
}

// The entries of a file of the notes: each one as a row, changed on enter, removed with ctrl+d, and one added from the last row
func (p *memoryPage) entries(name string) tea.Cmd {
	t := p.kit.Env.Theme
	title := memory.Title(name)
	var view *cards.List
	add := func() tea.Cmd {
		return p.kit.Ask(p.hub, "Add to "+title, cards.Field{ID: "text", Label: "Entry", Required: true,
			Help: "One fact on one line."}, "Add", func(text string) tea.Cmd {
			return p.change("Saving...", func() (*memoryv1.ChangeResponse, error) {
				return p.service.Add(p.kit.Env.Ctx, &memoryv1.AddRequest{Profile: p.profile, Target: name, Text: text})
			})
		})
	}
	// Lines over the entries and their rows, made once for each read of the notes and each style and handed back as the very ones while
	// neither changes, so long entries are neither cut to their first line nor painted again as the list is drawn
	var said []string
	var rows [][]string
	var made uint64
	var look theme.ID
	fresh := func() {
		if rows != nil && made == p.heard && look == p.kit.Env.Theme.ID() {
			return
		}
		t := p.kit.Env.Theme
		made, look, said = p.heard, t.ID(), nil
		file := p.file(name)
		if file != nil {
			said = []string{file.GetAbout() + ". " + strs.Number(float64(file.GetUsed())) + " of " + strs.Number(float64(file.GetLimit())) +
				" characters are used."}
			if path := file.GetPath(); path != "" {
				said = append(said, render.Dim("File: "+fsx.Tilde(path), t))
			}
			if !file.GetEnabled() {
				said = append(said, render.Warm("Off. The agent neither reads nor writes these until you turn it on.", t))
			}
			if len(file.GetEntries()) == 0 {
				said = append(said, render.Dim("No entries yet.", t))
			}
		}
		entries := file.GetEntries()
		rows = make([][]string, 0, len(entries)+1)
		for _, entry := range entries {
			rows = append(rows, []string{memory.FirstLine(entry)})
		}
		rows = append(rows, []string{"Add " + render.Dim(t.Glyphs.Forward, t)})
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Note,
		Key:     Memory + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			fresh()
			return said
		},
		Columns: []render.Column{{Flex: 1}},
		Rows: func() [][]string {
			fresh()
			return rows
		},
		Detail: func(i int) []string {
			file := p.file(name)
			entries := file.GetEntries()
			if i >= len(entries) {
				return []string{"Write a fact the agent keeps for every session."}
			}
			lines := strings.Split(entries[i], "\n")
			// When the entry was written, where a record of it is kept
			if written := file.GetWritten(); i < len(written) {
				if on := render.On(written[i].AsTime()); on != "" {
					lines = append(lines, render.Dim("Written "+on+".", p.kit.Env.Theme))
				}
			}
			return lines
		},
		Free: map[string]bool{"hub.add": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i >= len(p.file(name).GetEntries()) {
				return []wm.Hint{{Action: "hub.use", Label: "add"}}
			}
			return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "remove"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				entries := p.file(name).GetEntries()
				if i >= len(entries) {
					return add()
				}
				entry := entries[i]
				return p.kit.Ask(p.hub, "Change the entry", cards.Field{ID: "text", Label: "Entry", Value: entry, Required: true,
					Help: "The new text. To drop the entry, remove it from the list instead."}, "Save", func(text string) tea.Cmd {
					return p.change("Saving...", func() (*memoryv1.ChangeResponse, error) {
						return p.service.Edit(p.kit.Env.Ctx, &memoryv1.EditRequest{Profile: p.profile, Target: name, Entry: entry, Text: text})
					})
				})
			},
			"hub.add": func(*cards.List, int) tea.Cmd { return add() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				entries := p.file(name).GetEntries()
				if i >= len(entries) {
					return nil
				}
				entry := entries[i]
				l.Confirm(cards.Question{Text: "Remove “" + strs.Clip(memory.FirstLine(entry), 60) + "”?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
					return p.change("Removing...", func() (*memoryv1.ChangeResponse, error) {
						return p.service.Remove(p.kit.Env.Ctx, &memoryv1.RemoveRequest{Profile: p.profile, Target: name, Entry: entry})
					})
				})
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// Runs a change of the notes, says what became of it and reads the page again
func (p *memoryPage) change(busy string, call func() (*memoryv1.ChangeResponse, error)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(response *memoryv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(response.GetMessage()), p.load(nil))
	})
}

// The writes waiting for the user: approved on enter, dropped with ctrl+d
func (p *memoryPage) waiting() tea.Cmd {
	t := p.kit.Env.Theme
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Waiting",
		Glyph:   t.Glyphs.Approval,
		Key:     Memory + ":pending",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			lines := []string{"Changes to memory that wait for your yes. Approve one to save it, or drop it."}
			if len(p.state.GetPending()) == 0 {
				lines = []string{"No changes wait for you."}
			}
			// What waits here follows Approval: every change nobody was there to answer while it is on, while it is off only those of a
			// review nobody asked for that would change or remove an entry
			if p.state.GetApproval() {
				return append(lines, render.Dim("The agent asks before it saves to memory. A change nobody was there to answer waits here.", t))
			}
			return append(lines, render.Dim("The agent saves to memory without asking. Only a review you did not ask for leaves changes here, "+
				"when it would change or remove an entry.", t))
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			var rows [][]string
			for _, write := range p.state.GetPending() {
				rows = append(rows, []string{render.Relative(write.GetCreated().AsTime()), origin(write.GetOrigin()), memory.Title(write.GetTarget()) + ": " +
					headline(write.GetChanges())})
			}
			return rows
		},
		Detail: func(i int) []string {
			pending := p.state.GetPending()
			if i >= len(pending) {
				return nil
			}
			write := pending[i]
			lines := []string{memory.Title(write.GetTarget()) + ", asked by " + strs.Lower(origin(write.GetOrigin())) + "."}
			for _, change := range write.GetChanges() {
				lines = append(append(lines, ""), changeLines(change, t)...)
			}
			return lines
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.state.GetPending()) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "approve"}, {Action: "hub.remove", Label: "drop"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if pending := p.state.GetPending(); i < len(pending) {
					return p.approve(pending[i].GetId())
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				pending := p.state.GetPending()
				if i >= len(pending) {
					return nil
				}
				id := pending[i].GetId()
				l.Confirm(cards.Question{Text: "Drop this change? Memory stays unchanged.", Verb: "Drop", Deletes: true}, func() tea.Cmd {
					return p.reject(id)
				})
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	// The writes are read again as they stand, the user's look at them noted for Doctor
	p.looking = true
	return tea.Batch(p.hub.Push(view), p.load(nil))
}

func (p *memoryPage) approve(id string) tea.Cmd {
	if id == "" {
		return nil
	}
	return p.change("Saving...", func() (*memoryv1.ChangeResponse, error) {
		return p.service.Approve(p.kit.Env.Ctx, &memoryv1.PendingRequest{Profile: p.profile, Id: id})
	})
}

func (p *memoryPage) reject(id string) tea.Cmd {
	if id == "" {
		return nil
	}
	return p.change("Dropping...", func() (*memoryv1.ChangeResponse, error) {
		return p.service.Reject(p.kit.Env.Ctx, &memoryv1.PendingRequest{Profile: p.profile, Id: id})
	})
}

// Turns asking before saving on or off
func (p *memoryPage) approval(on bool) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: memoryconfig.WriteApproval, Value: strconv.FormatBool(on)})
	}, func(*configv1.SetResponse) tea.Cmd {
		note := "The agent saves to memory without asking."
		if on {
			note = "The agent asks before it saves to memory."
		}
		return tea.Batch(p.hub.Done(note), p.load(nil), p.options.Load(nil))
	})
}

// Uses the service, none for the notes alone, and says so
func (p *memoryPage) choose(name string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: memoryconfig.Service, Value: strconv.Quote(name)})
	}, func(*configv1.SetResponse) tea.Cmd {
		note := "The agent keeps only its notes. New sessions start this way."
		if s := p.find(name); s != nil {
			note = s.GetTitle() + " is the agent's memory service starting with the next session."
		}
		return tea.Batch(p.hub.Done(note), p.load(nil), p.options.Load(nil))
	})
}

func (p *memoryPage) find(name string) *memoryv1.Service {
	for _, s := range p.state.GetServices() {
		if s.GetName() == name {
			return s
		}
	}
	return nil
}

// Row of the page of a service: installing the program it runs, using it, an option, or the row of its advanced options with its cells
type serviceRow struct {
	install  bool
	use      bool
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

// The page of a service: how it stands, using it, and its options
func (p *memoryPage) servicePage(name string) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	t := p.kit.Env.Theme
	var shown []serviceRow
	var view *cards.List
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   s.GetTitle(),
		Glyph:   t.Glyphs.Note,
		Key:     Memory + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			now := p.find(name)
			if now == nil {
				return nil
			}
			lines := []string{strs.Full(now.GetAbout())}
			switch {
			case now.GetName() == p.state.GetService() && now.GetLacks() != "":
				lines = append(lines, render.Warm("Chosen, but it can't run. "+now.GetLacks(), t))
			case now.GetName() == p.state.GetService():
				lines = append(lines, render.Good("In use. It remembers for the agent in every new session.", t))
			case now.GetLacks() != "":
				lines = append(lines, render.Warm(now.GetLacks(), t))
			}
			if site := now.GetSite(); site != "" {
				lines = append(lines, render.Dim("More at "+site+".", t))
			}
			return lines
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			shown = p.serviceRows(name)
			cells := make([][]string, len(shown))
			for i, r := range shown {
				switch {
				case r.install:
					cells[i] = []string{"Install " + s.GetProgram(), render.Dim(t.Glyphs.Forward, t), render.Warm("Missing", t)}
				case r.use:
					cells[i] = []string{"Use", "", ""}
				case r.setting != nil:
					cells[i] = p.options.Cells(r.setting)
				default:
					cells[i] = r.cells
				}
			}
			return cells
		},
		Group: func(i int) string {
			if shown[i].use || shown[i].install {
				return ""
			}
			return "Options"
		},
		Detail: func(i int) []string {
			switch r := shown[i]; {
			case r.install:
				return []string{s.GetTitle() + " runs the program " + s.GetProgram() + ". Programs installs it."}
			case r.use:
				return []string{"Use " + s.GetTitle() + " alongside the agent's notes, starting with the next session."}
			case r.setting != nil:
				return p.options.Detail(r.setting, view.Cut(i, 2))
			}
			return []string{"Advanced " + s.GetTitle() + " settings."}
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, s.GetTitle()+" is no longer there.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return nil
			}
			switch r := shown[i]; {
			case r.install:
				return []wm.Hint{{Action: "hub.use", Label: "install"}}
			case r.use:
				return []wm.Hint{{Action: "hub.use", Label: "use"}}
			case r.advanced:
				return []wm.Hint{{Action: "hub.use", Label: "open"}}
			}
			return p.options.Hints(shown[i].setting)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.install:
					return p.kit.Open(packagesapp.Screen, profile.Join(p.profile, s.GetProgram()))
				case r.use:
					return p.use(name)
				case r.setting != nil:
					return p.options.Change(r.setting)
				}
				if _, _, open := p.serviceOptions(name); open != nil {
					return open()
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

func (p *memoryPage) serviceRows(name string) []serviceRow {
	s := p.find(name)
	if s == nil {
		return nil
	}
	var rows []serviceRow
	if s.GetProgram() != "" && s.GetLacks() != "" {
		rows = append(rows, serviceRow{install: true})
	}
	if s.GetName() != p.state.GetService() {
		rows = append(rows, serviceRow{use: true})
	}
	shown, advanced, _ := p.serviceOptions(name)
	for _, setting := range shown {
		rows = append(rows, serviceRow{setting: setting})
	}
	if advanced != nil {
		rows = append(rows, serviceRow{advanced: true, cells: advanced})
	}
	return rows
}

// Options of a service, those of its own section, and the row of its advanced ones with what it opens. In place while they are few
func (p *memoryPage) serviceOptions(name string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	section := memoryconfig.Section(name)
	everyday, rare := p.options.Own(section)
	if cells, open, ok := p.options.OwnAdvanced(section); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}

// Uses the service. One that lacks its API key asks for it first, in a job of one step that keeps the key and the choice only once the key
// is typed
func (p *memoryPage) use(name string) tea.Cmd {
	s := p.find(name)
	if s == nil {
		return nil
	}
	key := p.secret(s)
	if s.GetLacks() == "" || key == nil {
		return p.choose(name)
	}
	help := "Your " + s.GetTitle() + " API key."
	if site := s.GetSite(); site != "" {
		help += " Get one at " + site + "."
	}
	f := p.kit.Flow(p.hub, "Use "+s.GetTitle())
	return f.Ask("", []cards.Field{{ID: "key", Label: "API key", Kind: cards.FieldSecret, Required: true, Help: help}}, "Use",
		func(values map[string]string) tea.Cmd {
			typed := strings.TrimSpace(values["key"])
			p.hub.Busy("Saving...")
			return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
				ctx := p.kit.Env.Ctx
				if _, err := p.settings.Set(ctx, &configv1.SetRequest{Profile: p.profile, Key: key.GetKey(), Value: strconv.Quote(typed)}); err != nil {
					return nil, err
				}
				return p.settings.Set(ctx, &configv1.SetRequest{Profile: p.profile, Key: memoryconfig.Service, Value: strconv.Quote(name)})
			}, func(*configv1.SetResponse) tea.Cmd {
				return tea.Batch(p.hub.Done(s.GetTitle()+" is the agent's memory service starting with the next session."), f.End(), p.load(nil),
					p.options.Load(nil))
			})
		})
}

// The secret setting of a service, nil when it keeps none
func (p *memoryPage) secret(s *memoryv1.Service) *configv1.Setting {
	for _, key := range s.GetSettings() {
		if setting := p.options.Setting(key); setting != nil && setting.GetSecret() {
			return setting
		}
	}
	return nil
}

// Pages inside Memory that a search of Settings finds: the two files, the writes waiting and the page of each service
func memoryPages(kit *tui.Kit, service memoryv1connect.MemoryServiceClient, name string) []tui.Page {
	pages := []tui.Page{
		{Title: memory.Title(memory.Notes), About: memory.About(memory.Notes), Words: "MEMORY.md entries", Argument: "notes"},
		{Title: memory.Title(memory.User), About: memory.About(memory.User), Words: "USER.md profile entries", Argument: memory.User},
		{Title: "Waiting", About: "Memory changes awaiting approval", Words: "pending approve reject", Argument: "pending"},
	}
	state, err := service.State(kit.Env.Ctx, &memoryv1.StateRequest{Profile: name})
	if err != nil {
		return pages
	}
	for _, s := range state.GetServices() {
		pages = append(pages, tui.Page{Title: s.GetTitle(), About: "A service that remembers for the agent", Words: s.GetName() + " " + s.GetAbout(),
			Argument: s.GetName(), Keys: []string{memoryconfig.Section(s.GetName()) + "."}})
	}
	return pages
}

// Who asked for a staged write, as the user reads it
func origin(name string) string {
	if name == memory.OriginReview {
		return "Review"
	}
	return "Agent"
}

// One line of what a write waiting does, its first change and how many more
func headline(changes []*memoryv1.Change) string {
	if len(changes) == 0 {
		return ""
	}
	line := ""
	switch first := changes[0]; {
	case first.GetBefore() == "":
		line = "add “" + strs.Clip(memory.FirstLine(first.GetAfter()), 80) + "”"
	case first.GetAfter() == "":
		line = "remove “" + strs.Clip(memory.FirstLine(first.GetBefore()), 80) + "”"
	default:
		line = "change “" + strs.Clip(memory.FirstLine(first.GetBefore()), 60) + "”"
	}
	if more := len(changes) - 1; more > 0 {
		line += " and " + strs.Count(more, "more change")
	}
	return line
}

// Lines of one change a write waiting makes, the entry as it is and as it would be
func changeLines(change *memoryv1.Change, t theme.Theme) []string {
	quoted := func(label, text string) []string {
		lines := strings.Split(text, "\n")
		lines[0] = render.Dim(label, t) + lines[0]
		return lines
	}
	switch {
	case change.GetBefore() == "":
		return quoted("Adds  ", change.GetAfter())
	case change.GetAfter() == "":
		return quoted("Removes  ", change.GetBefore())
	}
	// Both labels take the width of the wider one, so the two texts start on one column
	return append(quoted("Now   ", change.GetBefore()), quoted("Then  ", change.GetAfter())...)
}
