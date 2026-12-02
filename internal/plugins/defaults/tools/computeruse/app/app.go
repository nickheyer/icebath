// Page of Computer use in the settings menu: the driver's page in Programs, which installs it, checking it and its health, the macOS
// permissions it needs, and the options of the area
package app

import (
	"errors"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	computeruseconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/computeruse/config"
	"github.com/nickheyer/icebath/v2/internal/profile"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	computerusev1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/computeruse/v1/computerusev1connect"
	"github.com/nickheyer/icebath/v2/pkg/lines"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of Computer use
const Screen = "computeruse"

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	views.Register(desk{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := computerusev1connect.NewComputerUseServiceClient(conn)
	settings := configv1connect.NewConfigServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAbilities,
		Order: 60,
		Title: "Computer use",
		Short: "Let the agent use the apps on your screen",
		Slash: []string{"computer"},
		Usage: "[@profile]",
		Area:  computeruseconfig.Key,
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			return (&page{kit: kit, service: service, settings: settings, profile: name}).open()
		},
	}}
}

type page struct {
	kit      *tui.Kit
	service  computerusev1connect.ComputerUseServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	list     *cards.List
	options  *configapp.Rows
	rows     []row
	// Checks of the health report a run of Health is limited to, and those it leaves out, by name
	only, skip []string
}

// Row of the page: a job, a choice of the checks of Health, an option or the row of the advanced options
type row struct {
	job      *job
	checks   *checks
	setting  *configv1.Setting
	advanced bool
}

type job struct {
	title, about, verb string
	run                func() tea.Cmd
}

// Checks of the health report a row picks by name: those Health is limited to, or those it leaves out
type checks struct {
	title, about string
	names        *[]string
}

func (p *page) open() tea.Cmd {
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Computer use",
		Glyph:   p.kit.Env.Theme.Glyphs.Tools,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"The agent sees the screen and uses the mouse and keyboard through cua-driver, a program on this computer."}
		},
		Columns: configapp.Columns,
		Rows: func() [][]string {
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				switch {
				case r.job != nil:
					cells[i] = []string{r.job.title, "", r.job.about}
				case r.checks != nil:
					cells[i] = []string{r.checks.title, named(*r.checks.names), r.checks.about}
				case r.setting != nil:
					cells[i] = p.options.Cells(r.setting)
				default:
					cells[i], _, _ = p.options.OwnAdvanced(computeruseconfig.Key)
				}
			}
			return cells
		},
		Group: func(i int) string {
			switch r := p.rows[i]; {
			case r.job != nil:
				return "Driver"
			case r.checks != nil:
				return "Health"
			}
			return "Options"
		},
		Detail: func(i int) []string {
			switch r := p.rows[i]; {
			case r.job != nil:
				return []string{r.job.about + "."}
			case r.checks != nil:
				return []string{r.checks.about + ".", "Names of checks as Health lists them, such as tcc_accessibility, apart by commas."}
			case r.setting != nil:
				return p.options.Detail(r.setting, p.list.Cut(i, 2))
			}
			return []string{"Settings of Computer use that few people change."}
		},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			switch r := p.rows[i]; {
			case r.job != nil:
				return []wm.Hint{{Action: "hub.use", Label: r.job.verb}}
			case r.checks != nil:
				return []wm.Hint{{Action: "hub.use", Label: "change"}, {Action: "hub.remove", Label: "clear"}}
			case r.setting != nil:
				return p.options.Hints(r.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				switch r := p.rows[i]; {
				case r.job != nil:
					return r.job.run()
				case r.checks != nil:
					return p.choose(r.checks)
				case r.setting != nil:
					return p.options.Change(r.setting)
				}
				_, open, _ := p.options.OwnAdvanced(computeruseconfig.Key)
				return open()
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				switch r := p.rows[i]; {
				case r.checks != nil:
					*r.checks.names = nil
					l.Refresh()
				case r.setting != nil:
					return p.options.Reset(l, r.setting)
				}
				return nil
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, p.hub, p.settings, p.profile)
	p.options.Watch(p.list)
	return tea.Batch(cmd, p.options.Load(nil))
}

func (p *page) order() []row {
	ctx := p.kit.Env.Ctx
	jobs := []*job{
		{title: "Program", about: "Install, check, update or pin cua-driver in Programs", verb: "open", run: p.program},
		{title: "Check", about: "See which cua-driver icebath uses and whether it works the way icebath needs", verb: "check", run: func() tea.Cmd {
			return p.run("Checking cua-driver", func() (stream, error) {
				return p.service.Status(ctx, &computerusev1.StatusRequest{Profile: p.profile})
			})
		}},
		{title: "Health", about: "Run the health checks of cua-driver and see each result", verb: "run", run: func() tea.Cmd {
			// The checks named now, taken on the UI loop, as the rows that name them may change while the job runs
			request := &computerusev1.DoctorRequest{Profile: p.profile, Include: slices.Clone(p.only), Skip: slices.Clone(p.skip)}
			return p.run("Health of cua-driver", func() (stream, error) {
				return p.service.Doctor(ctx, request)
			})
		}},
		{title: "Permissions", about: "See whether macOS lets cua-driver use Accessibility and Screen Recording", verb: "check", run: func() tea.Cmd {
			return p.run("Permissions", func() (stream, error) {
				return p.service.Permissions(ctx, &computerusev1.PermissionsRequest{Profile: p.profile})
			})
		}},
		{title: "Grant", about: "Open the macOS dialogs that grant those permissions to cua-driver", verb: "ask", run: func() tea.Cmd {
			return p.run("Asking macOS", func() (stream, error) {
				return p.service.Grant(ctx, &computerusev1.GrantRequest{Profile: p.profile})
			})
		}},
	}
	var rows []row
	for _, j := range jobs {
		rows = append(rows, row{job: j})
	}
	rows = append(rows, row{checks: &checks{title: "Only", about: "The checks Health runs, every one when none is named", names: &p.only}},
		row{checks: &checks{title: "Skip", about: "The checks Health leaves out", names: &p.skip}})
	everyday, rare := p.options.Own(computeruseconfig.Key)
	_, _, apart := p.options.OwnAdvanced(computeruseconfig.Key)
	if !apart {
		everyday = append(everyday, rare...)
	}
	for _, setting := range everyday {
		rows = append(rows, row{setting: setting})
	}
	if apart {
		rows = append(rows, row{advanced: true})
	}
	return rows
}

// Names of checks as a row shows them, every one when there are none
func named(names []string) string {
	if len(names) == 0 {
		return "All"
	}
	return strings.Join(names, ", ")
}

// Asks the names of the checks a row picks
func (p *page) choose(c *checks) tea.Cmd {
	f := p.kit.Flow(p.hub, c.title)
	field := cards.Field{ID: "names", Label: c.title, Value: strings.Join(*c.names, ", "), Select: true,
		Help: c.about + ". Names of checks as Health lists them, such as tcc_accessibility, apart by commas."}
	return f.Ask("", []cards.Field{field}, "Keep", func(values map[string]string) tea.Cmd {
		var names []string
		for _, name := range strings.FieldsFunc(values["names"], func(r rune) bool { return r == ',' || r == ' ' }) {
			names = append(names, strings.TrimSpace(name))
		}
		*c.names = names
		p.list.Refresh()
		return f.End()
	})
}

// A streamed command of the server
type stream interface {
	Receive() (*computerusev1.Event, error)
	Close() error
}

// Tone of a line of the server as a job page colors it
var tones = map[computerusev1.Tone]tui.Tone{computerusev1.Tone_TONE_STEP: tui.ToneStep, computerusev1.Tone_TONE_GOOD: tui.ToneGood,
	computerusev1.Tone_TONE_WARN: tui.ToneWarn, computerusev1.Tone_TONE_BAD: tui.ToneBad, computerusev1.Tone_TONE_DIM: tui.ToneDim}

// Runs a command of the server on a job page, its lines in their tones and what the driver itself prints line by line, each of its
// streams split on its own
func (p *page) run(title string, start func() (stream, error)) tea.Cmd {
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		s, err := start()
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer s.Close()
		stdout := lines.New(func(line string) { out.Line(line, tui.TonePlain) })
		stderr := lines.New(func(line string) { out.Line(line, tui.ToneDim) })
		defer stdout.Flush()
		defer stderr.Flush()
		// The exit code is the last event of a command, so a stream that ends without one ended before the command did
		exited := false
		outcome := tui.Stream(s.Receive, func(event *computerusev1.Event, outcome *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *computerusev1.Event_Line:
				out.Line(kind.Line.GetText(), tones[kind.Line.GetTone()])
			case *computerusev1.Event_Out:
				stdout.WriteString(kind.Out)
			case *computerusev1.Event_Err:
				stderr.WriteString(kind.Err)
			case *computerusev1.Event_ExitCode:
				stdout.Flush()
				stderr.Flush()
				exited, outcome.Problems = true, kind.ExitCode != 0
			}
		})
		if outcome.Err == nil && !exited {
			outcome.Err = errors.New("The server stopped answering before the command said whether it worked.")
		}
		return outcome
	}, nil)
}
