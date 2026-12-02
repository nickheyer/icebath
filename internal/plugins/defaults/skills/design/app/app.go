// The screen of the design skills: each pack with what its project says of it, switched on and off there; Impeccable's engine, found or
// downloaded there; Hallmark's checks run before it is switched on; and the settings of the packs and their checks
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
	{ID: "design.engine", Context: designContext, Label: "get the engine", Doc: "Find Impeccable's engine, or download it and check it",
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
		Usage:   "[@profile] [status|on|off|engine …]",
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
		Intro:   p.intro,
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
			return p.detail(p.rows[i], p.list.Cut(i, 2))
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
				p.hub.Busy("Reading the design skills…")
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
	p.hub.Busy("Reading the design skills…")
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

// Where the packs are served from, and the variables that override the settings
func (p *page) intro() []string {
	if !p.loaded || p.err != nil {
		return nil
	}
	t := p.kit.Env.Theme
	lines := []string{"Skills icebath carries: each pack's skills load by their slash commands, such as /egm:egm-review, /hallmark:hallmark " +
		"and /impeccable polish."}
	if folder := p.status.GetFolder(); folder != "" {
		lines = append(lines, render.Dim("Served from "+folder+".", t))
	}
	for _, over := range p.status.GetOverrides() {
		lines = append(lines, render.Warm(over, t))
	}
	return lines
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
	"home": "The one Impeccable's installer put in your home folder.", "cached": "A download checked against the digest the skill pins.",
	"path": "The one on the search path.", "downloaded": "Downloaded and checked just now."}

// Lines under the list about the row in hand
func (p *page) detail(r row, cut bool) []string {
	t := p.kit.Env.Theme
	switch {
	case r.pack != nil:
		pack := r.pack
		lines := []string{pack.GetAbout()}
		credit := strings.TrimSpace(strings.Join([]string{pack.GetAuthor(), pack.GetLicense(), pack.GetHomepage()}, " · "))
		lines = append(lines, render.Dim(strings.Trim(credit, " ·"), t))
		if skills := pack.GetSkills(); len(skills) > 0 {
			lines = append(lines, render.Dim(strs.Count(len(skills), "skill")+": "+strings.Join(skills, ", "), t))
		}
		if pack.GetName() == "hallmark" {
			if node := p.status.GetNode(); node != "" {
				lines = append(lines, render.Dim("Its scripts and its lint run on "+node+".", t))
			} else {
				lines = append(lines, render.Warm("Node, which its scripts and its lint run on, is not installed yet: checking Hallmark "+
					"installs it.", t))
			}
			lines = append(lines, p.press("design.hallmark", "checks every theme and reference of Hallmark, then switches it on.")...)
		}
		return append(lines, p.press("hub.use", "switches it on or off for this profile.")...)
	case r.engine:
		e := p.status.GetEngine()
		var lines []string
		if e.GetProgram() != "" {
			lines = append(lines, e.GetProgram(), render.Dim(sources[e.GetSource()], t))
		} else if e.GetError() != "" {
			lines = append(lines, render.Warm(e.GetError(), t))
		}
		lines = append(lines, render.Dim("The skill pins engine "+e.GetPinned()+", "+e.GetAsset()+" on this computer, kept at "+e.GetCache()+".", t))
		for _, passed := range e.GetPassed() {
			lines = append(lines, render.Dim(passed, t))
		}
		if !p.status.GetChecks() {
			lines = append(lines, render.Dim("Impeccable's checks of what the agent writes are off.", t))
		}
		for _, tally := range p.status.GetTallies() {
			lines = append(lines, render.Dim(tally.GetSaid()+" since icebath started", t))
		}
		return append(lines, p.press("hub.use", "finds the engine, or downloads it and checks it.")...)
	case r.setting != nil:
		return p.options.Detail(r.setting, cut)
	}
	return []string{"Settings of the design skills that few people change."}
}

// The line that says what the key of the action does, as the person bound it; none while no key is
func (p *page) press(action, does string) []string {
	key := p.kit.Env.Keys.Display(action)
	if key == "" {
		return nil
	}
	return []string{render.Dim(strs.Capital(key)+" "+does, p.kit.Env.Theme)}
}

func (p *page) hints(_ *cards.List, i int) []wm.Hint {
	engine := wm.Hint{Action: "design.engine"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{engine}
	}
	switch r := p.rows[i]; {
	case r.pack != nil && r.pack.GetName() == "hallmark":
		label := "switch on"
		if r.pack.GetOn() {
			label = "switch off"
		}
		return []wm.Hint{{Action: "hub.use", Label: label}, {Action: "design.hallmark"}}
	case r.pack != nil && r.pack.GetOn():
		return []wm.Hint{{Action: "hub.use", Label: "switch off"}, engine}
	case r.pack != nil:
		return []wm.Hint{{Action: "hub.use", Label: "switch on"}, engine}
	case r.engine:
		return []wm.Hint{{Action: "hub.use", Label: "get the engine"}}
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
	p.hub.Busy("Switching " + pack.GetTitle() + "…")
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
	p.hub.Busy("Getting Impeccable's engine…")
	return tui.Call(p.hub, func() (*designv1.EngineResponse, error) {
		return p.service.Engine(p.kit.Env.Ctx, &designv1.EngineRequest{Profile: p.profile, Install: true})
	}, func(response *designv1.EngineResponse) tea.Cmd {
		e := response.GetEngine()
		if e.GetProgram() == "" {
			return tea.Batch(p.hub.Fail(cmp.Or(e.GetError(), "No engine of Impeccable could be had.")), p.load())
		}
		return tea.Batch(p.hub.Done("Impeccable's engine is "+e.GetProgram()+"."), p.load())
	})
}

// Shows a long answer on a page of its own
func (p *page) show(title, text string) tea.Cmd {
	lines := strings.Split(text, "\n")
	page := cards.NewPage(p.kit.Env, cards.PageSpec{Title: title, Key: Screen + ":said", Lines: func(w int) []string {
		var out []string
		for _, line := range lines {
			out = append(out, strings.Split(render.Wrap(line, max(w, 8)), "\n")...)
		}
		return out
	}})
	return p.hub.Push(page)
}

// Runs a line of /design or of Hallmark's install commands on the screen: a short answer along the bottom, a longer one on a page of its
// own
func (p *page) command(line string) tea.Cmd {
	p.hub.Busy("Running /" + line + "…")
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
