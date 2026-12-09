// The Computer use page in the settings menu: a link to the driver page in Programs, which installs the driver, the driver check and the
// health run with its check filters, the macOS permissions that the driver needs, and the area options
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
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen identifies the Computer use screen.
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
	// only and skip limit a Health run by check name: only lists the health report checks to run, and skip lists the checks to leave out
	only, skip []string
}

// row is a page row: a job, a Health check filter, an option or the advanced options row.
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

// checks is a row that picks health report checks by name: the checks that limit a Health run, or the checks that a Health run leaves out.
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
				return []string{r.checks.about + ".", "Check names from Health, such as tcc_accessibility, separated by commas."}
			case r.setting != nil:
				return p.options.Detail(r.setting)
			}
			return nil
		},
		Facts: func(i int) []render.Fact { return p.options.Facts(p.rows[i].setting) },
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
			// The job copies the chosen checks on the UI loop because the rows that set them may change while the job runs
			request := &computerusev1.DoctorRequest{Profile: p.profile, Include: slices.Clone(p.only), Skip: slices.Clone(p.skip)}
			return p.run("cua-driver health", func() (stream, error) {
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
	rows = append(rows, row{checks: &checks{title: "Only", about: "The checks for Health to run (all when empty)", names: &p.only}},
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

// named shows the check names that a row lists, or All when the row has no names.
func named(names []string) string {
	if len(names) == 0 {
		return "All"
	}
	return strings.Join(names, ", ")
}

// choose asks the user for the check names that the row picks.
func (p *page) choose(c *checks) tea.Cmd {
	f := p.kit.Flow(p.hub, c.title)
	field := cards.Field{ID: "names", Label: c.title, Value: strings.Join(*c.names, ", "), Select: true,
		Help: c.about + ". Use check names from Health."}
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

// stream is a streamed server command.
type stream interface {
	Receive() (*computerusev1.Event, error)
	Close() error
}

// tones maps each server line tone to the tone that a job page uses.
var tones = map[computerusev1.Tone]tui.Tone{computerusev1.Tone_TONE_STEP: tui.ToneStep, computerusev1.Tone_TONE_GOOD: tui.ToneGood,
	computerusev1.Tone_TONE_WARN: tui.ToneWarn, computerusev1.Tone_TONE_BAD: tui.ToneBad, computerusev1.Tone_TONE_DIM: tui.ToneDim}

// run runs a server command on a job page. It shows the server lines in their tones and the driver output line by line, with stdout and
// stderr split into lines separately.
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
		// The exit code is the final event for a command, so a stream that ends without an exit code ended before the command finished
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
