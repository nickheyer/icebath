// The Design skills screen lists each pack with its project description and switches it on and off, finds or downloads the Impeccable
// engine, runs the Hallmark checks before Hallmark is switched on, and shows the pack settings and their checks
package app

import (
	"cmp"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	designconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/design/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	designv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/design/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/design/v1/designv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen ID for the Design skills page
const Screen = "design"

const designContext = "design"

var designKeys = []keys.Action{
	{ID: "design.engine", Context: designContext, Label: "install", Doc: "Find Impeccable's engine, or download it and check it",
		Default: []string{"e"}},
	{ID: "design.hallmark", Context: designContext, Label: "check Hallmark", Doc: "Check Hallmark's themes and references, then switch it on",
		Default: []string{"h"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := designv1connect.NewDesignServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAbilities,
		Order:   24,
		Title:   "Design skills",
		Short:   "Skill packs that design pages and review specs",
		Slash:   []string{"design"},
		Usage:   "[@profile] [status|on|off|engine ...]",
		Actions: designKeys,
		Where:   map[string]string{designContext: "Design skills"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

type row struct {
	pack     *designv1.Pack
	engine   bool
	setting  *configv1.Setting
	advanced bool
}

// The Design skills screen for one profile
type page struct {
	kit      *tui.Kit
	service  designv1connect.DesignServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	status   *designv1.StatusResponse
	loaded   bool
	err      error
	rows     []row
	advanced []string
	opening  func() tea.Cmd
}

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Design skills",
		Glyph:   t.Glyphs.Active,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{designContext},
		Primary: "hub.use",
		Columns: configapp.Columns,
		Status:  p.trailer,
		Rows: func() [][]string {
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = p.cells(r)
			}
			return cells
		},
		Group: func(i int) string {
			switch r := p.rows[i]; {
			case r.pack != nil:
				return "Packs"
			case r.engine:
				return "Impeccable"
			}
			return "Settings"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return p.detail(p.rows[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; {
			case r.pack != nil:
				node := ""
				if r.pack.GetName() == "hallmark" {
					node = p.status.GetNode()
				}
				return packFacts(r.pack, node)
			case r.engine:
				return p.engineFacts()
			}
			return p.options.Facts(p.rows[i].setting)
		},
		Words: func(i int) string {
			if pack := p.rows[i].pack; pack != nil {
				return pack.GetName() + " " + pack.GetAbout() + " " + strings.Join(pack.GetSkills(), " ")
			}
			return ""
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true, "design.engine": true, "design.hallmark": true},
		Hints: p.hints,
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) {
					return nil
				}
				switch r := p.rows[i]; {
				case r.pack != nil:
					return p.toggle(r.pack)
				case r.engine:
					return p.engine()
				case r.setting != nil:
					return p.options.Change(r.setting)
				case r.advanced && p.opening != nil:
					return p.opening()
				}
				return nil
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i >= 0 && i < len(p.rows) && p.rows[i].setting != nil {
					return p.options.Reset(l, p.rows[i].setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the design skills...")
				return tea.Batch(p.options.Load(nil), p.load())
			},
			"design.engine":   func(*cards.List, int) tea.Cmd { return p.engine() },
			"design.hallmark": func(*cards.List, int) tea.Cmd { return p.command("hallmark-install") },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	p.hub.Busy("Reading the design skills...")
	cmds := []tea.Cmd{cmd, p.options.Load(nil), p.load()}
	if words != "" {
		cmds = append(cmds, p.command("design "+words))
	}
	return tea.Batch(cmds...)
}

// drawable returns text from a design pack, the Impeccable engine, Node or the design service that is safe to draw with its line breaks
// kept. term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a line behind a
// carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG characters a terminal
// never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// packFacts returns a pack's labeled values: its author, license, homepage and skills, and the Node it runs on, safe to draw
func packFacts(pack *designv1.Pack, node string) []render.Fact {
	skills := make([]string, len(pack.GetSkills()))
	for i, skill := range pack.GetSkills() {
		skills[i] = plain(skill)
	}
	return []render.Fact{{Label: "Author", Value: plain(pack.GetAuthor())}, {Label: "License", Value: plain(pack.GetLicense())},
		{Label: "Homepage", Value: plain(pack.GetHomepage())}, {Label: "Skills", Value: strings.Join(skills, ", ")}, {Label: "Node", Value: plain(node)}}
}

// order returns the rows: the packs, the Impeccable engine, then the settings besides the pack switches, and the advanced settings row
func (p *page) order() []row {
	if !p.loaded {
		return nil
	}
	var rows []row
	for _, pack := range p.status.GetPacks() {
		rows = append(rows, row{pack: pack})
	}
	rows = append(rows, row{engine: true})
	everyday, _ := p.options.Own(designconfig.Key, designconfig.EGM, designconfig.Hallmark, designconfig.Impeccable)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	p.advanced, p.opening = nil, nil
	if cells, open, ok := p.options.OwnAdvanced(designconfig.Key, designconfig.EGM, designconfig.Hallmark, designconfig.Impeccable); ok {
		p.advanced, p.opening = cells, open
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// trailer returns the frame's trailer: the packs' serving folder.
func (p *page) trailer() string {
	if !p.loaded || p.err != nil || p.status.GetFolder() == "" {
		return ""
	}
	return "Served from " + plain(p.status.GetFolder())
}

// cells returns the cells for a row
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pack != nil:
		return []string{plain(r.pack.GetTitle()), p.kit.Mark(true, r.pack.GetOn()), ""}
	case r.engine:
		e := p.status.GetEngine()
		state := render.Warm("Not on this computer", t)
		if e.GetProgram() != "" {
			state = "Installed"
		}
		return []string{"Impeccable engine", "", state}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return p.advanced
}

// Sentences that say where an engine was found, by source
var sources = map[string]string{"named": "The program the settings name.", "bundled": "The build the skill ships.",
	"home": "Installed in your home folder by Impeccable's installer.", "cached": "A download checked against the skill's pinned digest.",
	"path": "Found on the search path.", "downloaded": "Downloaded and checked just now."}

// detail returns the lines under the list about the selected row
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pack != nil:
		pack := r.pack
		lines := []string{drawable(pack.GetAbout())}
		if pack.GetName() == "hallmark" && p.status.GetNode() == "" {
			lines = append(lines, render.Warm("Node is not installed. Hallmark's scripts and lint need it, and checking Hallmark installs it.", t))
		}
		return lines
	case r.engine:
		e := p.status.GetEngine()
		var lines []string
		switch {
		case e.GetProgram() != "":
			lines = append(lines, sources[e.GetSource()])
		case e.GetError() != "":
			lines = append(lines, render.Warm(drawable(e.GetError()), t))
		}
		if !p.status.GetChecks() {
			lines = append(lines, render.Dim("Impeccable's checks on the agent's writing are off.", t))
		}
		return lines
	case r.setting != nil:
		return p.options.Detail(r.setting)
	}
	return nil
}

// engineFacts returns the Impeccable engine's labeled values: its program, the engine the skill pins with its asset and store, the checks
// it passed, and its counts since icebath started. Each check and each count reads safe to draw on a line of its own.
func (p *page) engineFacts() []render.Fact {
	e := p.status.GetEngine()
	var tallies []string
	for _, tally := range p.status.GetTallies() {
		tallies = append(tallies, plain(tally.GetSaid()))
	}
	passed := make([]string, len(e.GetPassed()))
	for i, check := range e.GetPassed() {
		passed[i] = plain(check)
	}
	return []render.Fact{{Label: "Program", Value: plain(e.GetProgram())}, {Label: "Pinned", Value: plain(e.GetPinned())},
		{Label: "Asset", Value: plain(e.GetAsset())}, {Label: "Stored in", Value: plain(e.GetCache())},
		{Label: "Passed", Value: strings.Join(passed, "\n")}, {Label: "Since start", Value: strings.Join(tallies, "\n")}}
}

func (p *page) hints(_ *cards.List, i int) []wm.Hint {
	engine := wm.Hint{Action: "design.engine"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{engine}
	}
	switch r := p.rows[i]; {
	case r.pack != nil && r.pack.GetName() == "hallmark":
		label := "enable"
		if r.pack.GetOn() {
			label = "disable"
		}
		return []wm.Hint{{Action: "hub.use", Label: label}, {Action: "design.hallmark"}}
	case r.pack != nil && r.pack.GetOn():
		return []wm.Hint{{Action: "hub.use", Label: "disable"}, engine}
	case r.pack != nil:
		return []wm.Hint{{Action: "hub.use", Label: "enable"}, engine}
	case r.engine:
		return []wm.Hint{{Action: "hub.use", Label: "install"}}
	case r.setting != nil:
		return append(p.options.Hints(r.setting), engine)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, engine}
}

// Reads the design skills status
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		status, err := p.service.Status(p.kit.Env.Ctx, &designv1.StatusRequest{Profile: p.profile})
		return func() tea.Cmd {
			p.hub.Quiet()
			p.loaded, p.err = true, err
			if err == nil {
				p.status = status
			}
			p.list.Refresh()
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			return nil
		}
	})
}

// Switches one pack on or off
func (p *page) toggle(pack *designv1.Pack) tea.Cmd {
	on := !pack.GetOn()
	p.hub.Busy("Switching " + plain(pack.GetTitle()) + "...")
	return tui.Call(p.hub, func() (*designv1.PackResponse, error) {
		return p.service.Pack(p.kit.Env.Ctx, &designv1.PackRequest{Profile: p.profile, Name: pack.GetName(), On: on})
	}, func(*designv1.PackResponse) tea.Cmd {
		word := "off"
		if on {
			word = "on"
		}
		return tea.Batch(p.hub.Done(pack.GetTitle()+" is "+word+"."), p.options.Load(nil), p.load())
	})
}

// Finds Impeccable's engine, or downloads it and checks it
func (p *page) engine() tea.Cmd {
	p.hub.Busy("Getting Impeccable's engine...")
	return tui.Call(p.hub, func() (*designv1.EngineResponse, error) {
		return p.service.Engine(p.kit.Env.Ctx, &designv1.EngineRequest{Profile: p.profile, Install: true})
	}, func(response *designv1.EngineResponse) tea.Cmd {
		e := response.GetEngine()
		if e.GetProgram() == "" {
			return tea.Batch(p.hub.Fail(cmp.Or(e.GetError(), "Impeccable's engine could not be found or downloaded.")), p.load())
		}
		return tea.Batch(p.hub.Done("Impeccable's engine is "+e.GetProgram()+"."), p.load())
	})
}

// show shows a long answer on its own page, which wraps it to its width.
func (p *page) show(title, text string) tea.Cmd {
	return p.hub.Push(p.answered(title, text))
}

// answered returns the page for a long answer of the design service under title. The answer quotes pack files, Node and the engine, so
// it and its title are made safe to draw, and a carriage return in it breaks the line
func (p *page) answered(title, text string) *cards.Page {
	lines := strings.Split(render.Untab(drawable(text)), "\n")
	return cards.NewPage(p.kit.Env, cards.PageSpec{Title: plain(title), Key: Screen + ":said", Lines: func(int) []string { return lines }})
}

// Runs a /design line or a Hallmark install command on the screen: a short answer shows along the bottom, a longer one on its own
// page
func (p *page) command(line string) tea.Cmd {
	p.hub.Busy("Running /" + line + "...")
	return tui.Call(p.hub, func() (*designv1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &designv1.CommandRequest{Profile: p.profile, Line: line})
	}, func(response *designv1.CommandResponse) tea.Cmd {
		p.hub.Quiet()
		said := strings.TrimSpace(response.GetSaid())
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.options.Load(nil), p.load())
		}
		return tea.Batch(p.show("/"+line, said), p.options.Load(nil), p.load())
	})
}
