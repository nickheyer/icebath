// The screen of the design skills: each pack with what its project says of it, switched on and off there. Impeccable's engine, found or
// downloaded there. Hallmark's checks run before it is switched on. And the settings of the packs and their checks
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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the design skills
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

// The screen of one profile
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
				return []render.Fact{{Label: "Author", Value: r.pack.GetAuthor()}, {Label: "License", Value: r.pack.GetLicense()},
					{Label: "Homepage", Value: r.pack.GetHomepage()}, {Label: "Skills", Value: strings.Join(r.pack.GetSkills(), ", ")},
					{Label: "Node", Value: node}}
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

// Rows: the packs, Impeccable's engine, then the settings other than the switches of the packs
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
	return "Served from " + p.status.GetFolder()
}

// Cells of a row
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pack != nil:
		version := render.Dim(r.pack.GetVersion(), t)
		return []string{r.pack.GetTitle(), p.kit.Mark(true, r.pack.GetOn()), version}
	case r.engine:
		e := p.status.GetEngine()
		state := render.Warm("Not on this computer", t)
		if e.GetProgram() != "" {
			state = "Engine " + cmp.Or(e.GetVersion(), e.GetPinned())
		}
		return []string{"Impeccable engine", "", state}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return p.advanced
}

// Words of where an engine was found
var sources = map[string]string{"named": "The program the settings name.", "bundled": "The build the skill ships.",
	"home": "Installed in your home folder by Impeccable's installer.", "cached": "A download checked against the skill's pinned digest.",
	"path": "Found on the search path.", "downloaded": "Downloaded and checked just now."}

// Lines under the list about the row in hand
func (p *page) detail(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pack != nil:
		pack := r.pack
		lines := []string{pack.GetAbout()}
		if pack.GetName() == "hallmark" && p.status.GetNode() == "" {
			lines = append(lines, render.Warm("Node is not installed yet. Hallmark's scripts and lint need it, and checking Hallmark installs it.", t))
		}
		return lines
	case r.engine:
		e := p.status.GetEngine()
		var lines []string
		switch {
		case e.GetProgram() != "":
			lines = append(lines, sources[e.GetSource()])
		case e.GetError() != "":
			lines = append(lines, render.Warm(e.GetError(), t))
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

// The line that says what the key of the action does, as the user bound it. None while no key is
// engineFacts returns the Impeccable engine's labeled values: its program, the engine the skill pins with its asset and store, the checks
// it passed, and its counts since icebath started.
func (p *page) engineFacts() []render.Fact {
	e := p.status.GetEngine()
	var tallies []string
	for _, tally := range p.status.GetTallies() {
		tallies = append(tallies, tally.GetSaid())
	}
	return []render.Fact{{Label: "Program", Value: e.GetProgram()}, {Label: "Pinned", Value: e.GetPinned()}, {Label: "Asset", Value: e.GetAsset()},
		{Label: "Stored in", Value: e.GetCache()}, {Label: "Passed", Value: strings.Join(e.GetPassed(), "\n")},
		{Label: "Since start", Value: strings.Join(tallies, "\n")}}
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

// Reads how the design skills stand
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
				return p.hub.Fail(tui.Reason(err))
			}
			return nil
		}
	})
}

// Switches one pack on or off
func (p *page) toggle(pack *designv1.Pack) tea.Cmd {
	on := !pack.GetOn()
	p.hub.Busy("Switching " + pack.GetTitle() + "...")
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
	lines := strings.Split(render.Untab(text), "\n")
	page := cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: Screen + ":said", Lines: func(int) []string { return lines }})
	return p.hub.Push(page)
}

// Runs a line of /design or of Hallmark's install commands on the screen: a short answer along the bottom, a longer one on a page of its
// own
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
