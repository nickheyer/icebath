package app

import (
	"path/filepath"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	"github.com/nickheyer/icebath/v2/internal/memory"
	memoryconfig "github.com/nickheyer/icebath/v2/internal/memory/config"
	packagesapp "github.com/nickheyer/icebath/v2/internal/packages/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	memoryv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/memory/v1/memoryv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// memoryPage is one profile's Memory page, with the state every view inside it reads.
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
	// asked counts state read requests and heard is the number of the last answer taken. told is the number of the reread request that ends
	// the busy note on the hub, or zero when no reread note shows
	asked, heard, told uint64
	// note is the number of the busy note that a reread shows until told answers
	note int
	// looking reports whether the next state read comes from a user who opened the waiting writes. That read marks the writes as seen
	looking bool
}

// memoryRow is one row on the first view: a notes file, the waiting writes, the no-service choice, a service, an option, or the advanced
// options row with its cells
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
		Detail: func(i int) []string { return p.detail(shown[i]) },
		Facts: func(i int) []render.Fact {
			if s := shown[i].service; s != nil && len(s.GetTools()) > 0 {
				return []render.Fact{{Label: "Tools", Value: strs.Number(float64(len(s.GetTools())))}}
			}
			return p.options.Facts(shown[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true},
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
	// The option rows join the state rows after the options load, and the page then reaches the opening target after both loads
	return tea.Batch(cmd, p.load(func() tea.Cmd { return p.options.Load(func() tea.Cmd { return p.reach(target) }) }))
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

// ownOptions returns the memory section options without the service options, which stay on the service pages. It also returns the
// advanced options row and the action that opens that row. While the advanced options are few, they join the list and no advanced row
// shows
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

func (p *memoryPage) detail(r memoryRow) []string {
	t := p.kit.Env.Theme
	switch {
	case r.file != nil:
		var off []string
		if !r.file.GetEnabled() {
			off = []string{render.Dim("Disabled. Turn it on below to enable.", t)}
		}
		return render.Blocks([]string{r.file.GetAbout() + ", " + strs.Count(len(r.file.GetEntries()), "entry") + "."}, off)
	case r.pending:
		return []string{"Pending memory changes waiting for review."}
	case r.none:
		return []string{"Use built-in memory files only."}
	case r.service != nil:
		var lacks []string
		if why := r.service.GetLacks(); why != "" {
			lacks = []string{render.Warm(why, t)}
		}
		return render.Blocks([]string{strs.Full(r.service.GetAbout())}, lacks)
	case r.setting != nil:
		return p.options.Detail(r.setting)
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

// reach goes to the target given when the page opened: a file, the waiting writes, approving or dropping a waiting write, the approval
// switch, or a service page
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
			// A reread's busy note ends when it answers, and a note for other work started in the meantime stays
			if p.told > 0 && at >= p.told {
				p.told = 0
				p.hub.Over(p.note)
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
			case err != nil && p.options.Err() == nil:
				// One toast says why the read failed, and failed option rows already raised it when they failed too
				return p.hub.Fail(lang.Reason(err))
			case then == nil || err != nil:
				return nil
			}
			return then()
		}
	})
}

// again reads the state and the option rows again when the user asks, with a busy note on the hub until the state answers.
func (p *memoryPage) again() tea.Cmd {
	p.note = p.hub.Busy("Reading memory again...")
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

// entries shows a notes file's entries: each one whole as a row, changed with enter, removed with ctrl+d, and a new one added from the
// last row.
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
	// rows has the entry rows, each a whole entry on one line, made once for each notes read and each style and returned unchanged while
	// neither changes, so long entries are not painted again while the list is drawn
	var rows [][]string
	var made uint64
	var look theme.ID
	fresh := func() {
		if rows != nil && made == p.heard && look == p.kit.Env.Theme.ID() {
			return
		}
		t := p.kit.Env.Theme
		made, look = p.heard, t.ID()
		entries := p.file(name).GetEntries()
		rows = make([][]string, 0, len(entries)+1)
		for _, entry := range entries {
			rows = append(rows, []string{strs.Line(entry)})
		}
		rows = append(rows, []string{"Add " + render.Dim(t.Glyphs.Forward, t)})
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Note,
		Key:     Memory + ":" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		// The intro is the file's static description and the space used sits in the frame's trailer, so no row moves when the notes are
		// read again
		Intro: func() []string { return []string{memory.About(name) + "."} },
		Status: func() string {
			file := p.file(name)
			if file == nil {
				return ""
			}
			return strs.Number(float64(file.GetUsed())) + " of " + strs.Number(float64(file.GetLimit())) + " characters"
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
			return strings.Split(render.Untab(entries[i]), "\n")
		},
		Facts: func(i int) []render.Fact {
			file := p.file(name)
			path := render.Fact{Label: "File", Value: filepath.Clean(file.GetPath())}
			// An entry has a write time only when its write record is kept
			if written := file.GetWritten(); i >= 0 && i < len(written) {
				return []render.Fact{{Label: "Written", Value: strs.When(written[i].AsTime())}, path}
			}
			return []render.Fact{path}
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
				l.Confirm(cards.Question{Text: "Remove “" + strs.Line(entry) + "”?", Verb: "Remove", Deletes: true}, func() tea.Cmd {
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

// change runs a notes change, shows its result message and reads the page again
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
			// Approval decides the waiting changes: every unanswered change while it is on, and otherwise only an unrequested review's change
			// or removal of an entry
			if p.state.GetApproval() {
				return []string{"The agent asks before it saves to memory, and unanswered changes wait here."}
			}
			return []string{"The agent saves to memory without asking. Only unrequested reviews that change or remove an entry wait here."}
		},
		Columns: []render.Column{{}, {}, {}, {Flex: 1}},
		Rows: func() [][]string {
			var rows [][]string
			for _, write := range p.state.GetPending() {
				rows = append(rows, []string{strs.Relative(write.GetCreated().AsTime()), origin(write.GetOrigin()), memory.Title(write.GetTarget()),
					headline(write.GetChanges())})
			}
			return rows
		},
		Facts: func(i int) []render.Fact {
			pending := p.state.GetPending()
			if i >= len(pending) {
				return nil
			}
			var facts []render.Fact
			for _, change := range pending[i].GetChanges() {
				facts = append(facts, changeFacts(change)...)
			}
			return facts
		},
		Empty: func() string { return "No waiting changes yet." },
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
	// The state is read again to show the current writes, and that read records for Doctor that the user saw the writes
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

// choose switches to the service, or to the notes only when name is empty, and reports the change.
func (p *memoryPage) choose(name string) tea.Cmd {
	p.hub.Busy("Saving...")
	return tui.Call(p.hub, func() (*configv1.SetResponse, error) {
		return p.settings.Set(p.kit.Env.Ctx, &configv1.SetRequest{Profile: p.profile, Key: memoryconfig.Service, Value: strconv.Quote(name)})
	}, func(*configv1.SetResponse) tea.Cmd {
		note := "The agent keeps only its notes, starting with the next session."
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

// serviceRow is one row on a service page: installing the service program, using the service, an option, or the advanced options row
// with its cells
type serviceRow struct {
	install  bool
	use      bool
	setting  *configv1.Setting
	advanced bool
	cells    []string
}

// servicePage shows a service's page: its status, using it, and its options.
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
		// The service's state sits in the frame's trailer, so no row moves when it changes
		Intro: func() []string { return []string{strs.Full(s.GetAbout())} },
		Status: func() string {
			now := p.find(name)
			switch {
			case now == nil:
				return ""
			case now.GetName() == p.state.GetService() && now.GetLacks() != "":
				return "Chosen, but it can't run"
			case now.GetName() == p.state.GetService():
				return "In use"
			case now.GetLacks() != "":
				return "Needs setting up"
			}
			return "Ready"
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
				return p.options.Detail(r.setting)
			}
			return []string{"Advanced " + s.GetTitle() + " settings."}
		},
		Facts: func(i int) []render.Fact {
			if r := shown[i]; r.install || r.use {
				return []render.Fact{{Label: "Site", Value: p.find(name).GetSite()}}
			}
			return p.options.Facts(shown[i].setting)
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "There is no memory service "+s.GetTitle()+".") },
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

// serviceOptions returns the options in the service's own section, the advanced options row and the action that opens that row. While
// the advanced options are few, they join the list and no advanced row shows
func (p *memoryPage) serviceOptions(name string) (shown []*configv1.Setting, advanced []string, open func() tea.Cmd) {
	section := memoryconfig.Section(name)
	everyday, rare := p.options.Own(section)
	if cells, open, ok := p.options.OwnAdvanced(section); ok {
		return everyday, cells, open
	}
	return append(everyday, rare...), nil, nil
}

// use switches to the service. A service that lacks its API key asks for the key first in a one-step job, which saves the key and the
// choice only after the user types the key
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
		help += " Get a key at " + site + "."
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

// secret returns the secret setting for a service, or nil when the service has no secret setting
func (p *memoryPage) secret(s *memoryv1.Service) *configv1.Setting {
	for _, key := range s.GetSettings() {
		if setting := p.options.Setting(key); setting != nil && setting.GetSecret() {
			return setting
		}
	}
	return nil
}

// memoryPages returns the Memory pages that a Settings search finds: the two files, the waiting writes and a page for each service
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

// origin returns who asked for a staged write, in words.
func origin(name string) string {
	if name == memory.OriginReview {
		return "Review"
	}
	return "Agent"
}

// headline returns what a waiting write does, in a few words: whether its one change adds, removes or changes an entry, or how many
// changes it has. The detail pane shows every change whole.
func headline(changes []*memoryv1.Change) string {
	switch {
	case len(changes) == 0:
		return ""
	case len(changes) > 1:
		return strs.Count(len(changes), "change")
	case changes[0].GetBefore() == "":
		return "Adds an entry"
	case changes[0].GetAfter() == "":
		return "Removes an entry"
	}
	return "Changes an entry"
}

// changeFacts returns a waiting change's labeled values: the entry it adds or removes, or the entry now and then.
func changeFacts(change *memoryv1.Change) []render.Fact {
	switch {
	case change.GetBefore() == "":
		return []render.Fact{{Label: "Adds", Value: render.Untab(change.GetAfter())}}
	case change.GetAfter() == "":
		return []render.Fact{{Label: "Removes", Value: render.Untab(change.GetBefore())}}
	}
	return []render.Fact{{Label: "Now", Value: render.Untab(change.GetBefore())}, {Label: "Then", Value: render.Untab(change.GetAfter())}}
}
