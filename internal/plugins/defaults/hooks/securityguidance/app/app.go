// The screen of security guidance: whether it warns and what it does on a dangerous write, each pattern of dangerous code with whether it
// warns and how often it matched, turned on and off there, a file looked at for patterns, and the settings of security guidance
package app

import (
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	securityguidanceconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/hooks/securityguidance/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	securityguidancev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/securityguidance/v1/securityguidancev1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of security guidance
const Screen = "securityguidance"

const guidanceContext = "securityguidance"

var guidanceKeys = []keys.Action{
	{ID: "securityguidance.scan", Context: guidanceContext, Label: "scan a file", Doc: "Look for patterns of dangerous code in a file",
		Default: []string{"s"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := securityguidancev1connect.NewSecurityGuidanceServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupSafety,
		Order:   40,
		Title:   "Security guidance",
		Short:   "Warn the agent of dangerous code it writes",
		Slash:   []string{"security-guidance"},
		Usage:   "[@profile] [status|on|off|mode|rules|rule|scan …]",
		Actions: guidanceKeys,
		Where:   map[string]string{guidanceContext: "Security guidance"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

type row struct {
	rule     *securityguidancev1.Rule
	setting  *configv1.Setting
	advanced bool
}

// The screen of one profile
type page struct {
	kit      *tui.Kit
	service  securityguidancev1connect.SecurityGuidanceServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	status   *securityguidancev1.StatusResponse
	loaded   bool
	err      error
	rows     []row
	advanced []string
	opening  func() tea.Cmd
}

func (p *page) open(words string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Security guidance",
		Glyph:   t.Glyphs.Active,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{guidanceContext},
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
			if p.rows[i].rule != nil {
				return "Patterns"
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
			if rule := p.rows[i].rule; rule != nil {
				return rule.GetName() + " " + rule.GetAbout()
			}
			return ""
		},
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true, "securityguidance.scan": true},
		Hints: p.hints,
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.rows) {
					return nil
				}
				switch r := p.rows[i]; {
				case r.rule != nil:
					return p.toggle(r.rule)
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
				p.hub.Busy("Reading security guidance…")
				return tea.Batch(p.options.Load(nil), p.load())
			},
			"securityguidance.scan": func(*cards.List, int) tea.Cmd { return p.scan() },
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.options.Watch(p.list)
	p.hub.Busy("Reading security guidance…")
	cmds := []tea.Cmd{cmd, p.options.Load(nil), p.load()}
	if words != "" {
		cmds = append(cmds, p.command(words))
	}
	return tea.Batch(cmds...)
}

// Rows: the patterns, then the settings
func (p *page) order() []row {
	if !p.loaded {
		return nil
	}
	var rows []row
	for _, rule := range p.status.GetRules() {
		rows = append(rows, row{rule: rule})
	}
	everyday, _ := p.options.Own(securityguidanceconfig.Key)
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	p.advanced, p.opening = nil, nil
	if cells, open, ok := p.options.OwnAdvanced(securityguidanceconfig.Key); ok {
		p.advanced, p.opening = cells, open
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// Whether it warns and what it does on a dangerous write, and the variables that override the settings
func (p *page) intro() []string {
	if !p.loaded || p.err != nil {
		return nil
	}
	t := p.kit.Env.Theme
	s := p.status
	if !s.GetEnabled() {
		return []string{render.Warm("Security guidance is off, so nothing warns of dangerous code the agent writes. Turn it on below.", t)}
	}
	said := map[string]string{"warn": "The agent is handed guidance when a file it writes takes in a dangerous pattern, and the write goes through.",
		"first": "The first write of each file that takes in a dangerous pattern is refused with guidance; the same write again goes through.",
		"block": "Every write that takes in a dangerous pattern is refused with guidance."}[s.GetMode()]
	lines := []string{said}
	for _, over := range s.GetOverrides() {
		lines = append(lines, render.Warm(strs.Capital(over)+" in this profile's environment.", t))
	}
	return lines
}

// Cells of a row
func (p *page) cells(r row) []string {
	t := p.kit.Env.Theme
	switch {
	case r.rule != nil:
		rule := r.rule
		state := render.Dim("No matches", t)
		if n := rule.GetWarned() + rule.GetRefused(); n > 0 {
			state = strs.Count(int(n), "match")
		}
		if rule.GetBroken() != "" {
			state = render.Bad("Pattern does not compile", t)
		}
		return []string{rule.GetTitle(), p.kit.Mark(true, rule.GetOn() && rule.GetBroken() == ""), state}
	case r.setting != nil:
		return p.options.Cells(r.setting)
	}
	return p.advanced
}

// Lines under the list about the row in hand
func (p *page) detail(r row, cut bool) []string {
	t := p.kit.Env.Theme
	switch {
	case r.rule != nil:
		rule := r.rule
		lines := []string{rule.GetAbout() + ".", render.Dim(rule.GetName(), t)}
		if rule.GetWarned() > 0 || rule.GetRefused() > 0 {
			lines = append(lines, render.Dim("Since icebath started: warned "+strconv.Itoa(int(rule.GetWarned()))+", refused "+
				strconv.Itoa(int(rule.GetRefused()))+".", t))
		}
		if broken := rule.GetBroken(); broken != "" {
			lines = append(lines, render.Bad(broken, t))
		}
		return append(lines, render.Dim("Enter turns it on or off for this profile.", t))
	case r.setting != nil:
		return p.options.Detail(r.setting, cut)
	}
	return []string{"Settings of security guidance that few people change."}
}

func (p *page) hints(_ *cards.List, i int) []wm.Hint {
	scan := wm.Hint{Action: "securityguidance.scan"}
	if i < 0 || i >= len(p.rows) {
		return []wm.Hint{scan}
	}
	switch r := p.rows[i]; {
	case r.rule != nil && r.rule.GetOn():
		return []wm.Hint{{Action: "hub.use", Label: "turn off"}, scan}
	case r.rule != nil:
		return []wm.Hint{{Action: "hub.use", Label: "turn on"}, scan}
	case r.setting != nil:
		return append(p.options.Hints(r.setting), scan)
	}
	return []wm.Hint{{Action: "hub.use", Label: "open"}, scan}
}

// Reads how security guidance stands
func (p *page) load() tea.Cmd {
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		status, err := p.service.Status(p.kit.Env.Ctx, &securityguidancev1.StatusRequest{Profile: p.profile})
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

// Turns one pattern on or off
func (p *page) toggle(rule *securityguidancev1.Rule) tea.Cmd {
	on := !rule.GetOn()
	p.hub.Busy("Changing the pattern…")
	return tui.Call(p.hub, func() (*securityguidancev1.RuleResponse, error) {
		return p.service.Rule(p.kit.Env.Ctx, &securityguidancev1.RuleRequest{Profile: p.profile, Name: rule.GetName(), On: on})
	}, func(*securityguidancev1.RuleResponse) tea.Cmd {
		word := "off"
		if on {
			word = "on"
		}
		return tea.Batch(p.hub.Done(rule.GetTitle()+" is "+word+"."), p.options.Load(nil), p.load())
	})
}

// Asks for a file of the computer of the server and shows the patterns it holds with the guidance they give
func (p *page) scan() tea.Cmd {
	field := cards.Field{Label: "File", Help: "A file of the computer icebath runs on, such as ~/project/app.py."}
	return p.kit.Ask(p.hub, "Scan a file", field, "Scan", func(text string) tea.Cmd {
		path := strings.TrimSpace(text)
		p.hub.Busy("Looking at " + path + "…")
		return tui.Call(p.hub, func() (*securityguidancev1.ScanResponse, error) {
			return p.service.Scan(p.kit.Env.Ctx, &securityguidancev1.ScanRequest{Profile: p.profile, Path: path})
		}, func(response *securityguidancev1.ScanResponse) tea.Cmd {
			p.hub.Quiet()
			if len(response.GetFindings()) == 0 {
				return p.hub.Done("No pattern of dangerous code matches " + path + ".")
			}
			return p.show("Patterns in "+path, strings.TrimSpace(response.GetGuidance()))
		})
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

// Runs words typed after /security-guidance on the screen: a short answer along the bottom, a longer one on a page of its own
func (p *page) command(words string) tea.Cmd {
	return tui.Call(p.hub, func() (*securityguidancev1.CommandResponse, error) {
		return p.service.Command(p.kit.Env.Ctx, &securityguidancev1.CommandRequest{Profile: p.profile, Line: words})
	}, func(response *securityguidancev1.CommandResponse) tea.Cmd {
		said := strings.TrimSpace(response.GetSaid())
		if !strings.Contains(said, "\n") {
			return tea.Batch(p.hub.Done(said), p.options.Load(nil), p.load())
		}
		return tea.Batch(p.show("/security-guidance "+words, said), p.options.Load(nil), p.load())
	})
}
