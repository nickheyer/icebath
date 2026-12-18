// Package app provides the Verify screen and tool views for building, testing, and starting projects.
package app

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/recipes"
	verifytools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/verify/tools"
	"github.com/nickheyer/icebath/v2/internal/profile"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	verifyv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/verify/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/verify/v1/verifyv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the ID for the Verify screen.
const Screen = "verify"

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	views.Register(results{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := verifyv1connect.NewVerifyServiceClient(conn)
	return []tui.Screen{{
		ID:    Screen,
		Group: tui.GroupAbilities,
		Order: 95,
		Title: "Verify",
		Short: "Build, test and start the project in this folder",
		Slash: []string{"verify"},
		Usage: "[@profile]",
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, _ := profile.Split(argument)
			p := &page{kit: kit, service: service, folder: kit.Env.WorkDir(), steps: verifytools.Steps(),
				limit: seconds(recipes.PhaseTimeout), wait: seconds(recipes.ReadyTimeout)}
			// Associate runs opened beside a session window with that session and profile unless another profile is given.
			if shown, ok := kit.Focused().(tui.Sessioned); ok && (name == "" || name == shown.Profile()) {
				p.session, name = shown.Session(), shown.Profile()
			}
			p.profile = name
			return p.open()
		},
	}}
}

func seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// page renders the Verify configuration and launch view for a directory.
type page struct {
	kit     *tui.Kit
	service verifyv1connect.VerifyServiceClient
	profile string
	// Focused session ID when opened (empty if none); runs record evidence for this session.
	session string
	folder  string
	hub     *cards.Hub
	list    *cards.List
	// Run options (selected phases, readiness port with 0 meaning recipe default, timeouts, and whether to save).
	steps       []string
	port        int
	limit, wait time.Duration
	save        bool
	rows        []row
}

// row represents a runnable action or configurable option on the Verify page.
type row struct {
	title, value, about string
	group               string
	use                 func() tea.Cmd
	verb                string
}

func (p *page) open() tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Verify",
		Glyph:   t.Glyphs.Check,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			return []string{"Check that the project in " + render.CleanLine(p.folder) + " works."}
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			cur := p.kit.Env.Theme
			p.rows = p.order()
			cells := make([][]string, len(p.rows))
			for i, r := range p.rows {
				cells[i] = []string{r.title, r.value, render.Dim(r.about, cur)}
			}
			return cells
		},
		Group: func(i int) string { return p.rows[i].group },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.rows) {
				return nil
			}
			return []wm.Hint{{Action: "hub.use", Label: p.rows[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return p.rows[i].use() },
		},
	})
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	return cmd
}

// order builds the current list of actions and option rows.
func (p *page) order() []row {
	chosen := make([]string, 0, len(p.steps))
	for _, step := range verifytools.Steps() {
		if slices.Contains(p.steps, step) {
			chosen = append(chosen, strings.ToLower(verifytools.Word(step)))
		}
	}
	saves := ""
	if p.save {
		saves = ", saving the recipe"
	}
	return []row{
		{title: "Run", about: strs.Capital(strs.And(chosen)) + saves, group: "Verify", verb: "run", use: p.run},
		{title: "Recipe", about: "Show build and run recipe without executing" + saves, group: "Verify", verb: "show",
			use: func() tea.Cmd { return p.verify("Recipe", &verifyv1.RunRequest{DetectOnly: true, Save: p.save}) }},
		{title: "Steps", value: p.stepsValue(), about: "Phases to run", group: "Options", verb: "choose", use: p.chooseSteps},
		{title: "Port", value: p.portValue(), about: "Port polled for app readiness", group: "Options", verb: "change",
			use: p.changePort},
		{title: "Limit", value: strs.Span(p.limit), about: "Time limit per step command", group: "Options", verb: "change",
			use: func() tea.Cmd { return p.changeTime("Limit", "Time limit per step command.", &p.limit) }},
		{title: "Wait", value: strs.Span(p.wait), about: "Maximum wait for app readiness", group: "Options", verb: "change",
			use: func() tea.Cmd { return p.changeTime("Wait", "Maximum wait for app readiness.", &p.wait) }},
		{title: "Save", value: strs.OnOff(p.save), about: "Save recipe to .icebath/environment.json", group: "Options",
			verb: "turn " + strings.ToLower(strs.OnOff(!p.save)), use: func() tea.Cmd { p.save = !p.save; p.list.Refresh(); return nil }},
	}
}

// stepsValue formats the selected phases, or "All" if all are enabled.
func (p *page) stepsValue() string {
	if len(p.steps) == len(verifytools.Steps()) {
		return "All"
	}
	var words []string
	for _, step := range verifytools.Steps() {
		if slices.Contains(p.steps, step) {
			words = append(words, verifytools.Word(step))
		}
	}
	return strings.Join(words, ", ")
}

func (p *page) portValue() string {
	if p.port == 0 {
		return "Found"
	}
	return strconv.Itoa(p.port)
}

// run starts verification for the selected phases.
func (p *page) run() tea.Cmd {
	request := &verifyv1.RunRequest{Save: p.save}
	if len(p.steps) < len(verifytools.Steps()) {
		request.Phases, request.SkipStart = slices.Clone(p.steps), !slices.Contains(p.steps, "start")
	}
	return p.verify("Verify", request)
}

// chooseSteps opens a form to toggle verification phases.
func (p *page) chooseSteps() tea.Cmd {
	var fields []cards.Field
	for _, step := range verifytools.Steps() {
		fields = append(fields, cards.Field{ID: step, Label: verifytools.Word(step), Kind: cards.FieldBool,
			Value: strconv.FormatBool(slices.Contains(p.steps, step)), Help: stepHelp(step)})
	}
	f := p.kit.Flow(p.hub, "Steps")
	return f.Ask("Select phases to run, in order.", fields, "Keep", func(values map[string]string) tea.Cmd {
		var steps []string
		for _, step := range verifytools.Steps() {
			if values[step] == "true" {
				steps = append(steps, step)
			}
		}
		if len(steps) == 0 {
			return p.hub.Fail("Choose at least one step.")
		}
		p.steps = steps
		p.list.Refresh()
		return f.End()
	})
}

// stepHelp describes a verification phase, or returns "" for an unknown phase.
func stepHelp(step string) string {
	switch step {
	case "bootstrap":
		return "Install project dependencies."
	case "build":
		return "Build the project."
	case "test":
		return "Run tests and checks."
	case "start":
		return "Start the app, wait for readiness, and stop it."
	}
	return ""
}

// changePort opens a form to configure the readiness check port.
func (p *page) changePort() tea.Cmd {
	value := ""
	if p.port != 0 {
		value = strconv.Itoa(p.port)
	}
	f := p.kit.Flow(p.hub, "Port")
	field := cards.Field{ID: "port", Label: "Port", Value: value, Select: true, Check: func(text string) string {
		if text = strings.TrimSpace(text); text == "" {
			return ""
		}
		if n, err := strconv.Atoi(text); err != nil || n < 1 || n > 65535 {
			return "A port is a number from 1 to 65535."
		}
		return ""
	}}
	return f.Ask("", []cards.Field{field}, "Keep", func(values map[string]string) tea.Cmd {
		p.port, _ = strconv.Atoi(strings.TrimSpace(values["port"]))
		p.list.Refresh()
		return f.End()
	})
}

// changeTime opens a duration input form.
func (p *page) changeTime(title, help string, into *time.Duration) tea.Cmd {
	f := p.kit.Flow(p.hub, title)
	field := cards.Field{ID: "time", Label: title, Value: typed(*into), Select: true, Help: help + " A number with s, m or h.",
		Check: func(text string) string {
			if _, ok := length(text); !ok {
				return "Write a number with s, m or h."
			}
			return ""
		}}
	return f.Ask("", []cards.Field{field}, "Keep", func(values map[string]string) tea.Cmd {
		*into, _ = length(values["time"])
		p.list.Refresh()
		return f.End()
	})
}

// length parses a positive duration in seconds or with s/m/h suffixes.
func length(text string) (time.Duration, bool) {
	d, ok := config.Length(text, time.Second)
	return d, ok && d > 0
}

// typed formats duration d concisely without trailing 0s or 0m units.
func typed(d time.Duration) string {
	spelled := d.String()
	for _, zero := range []string{"0s", "0m"} {
		if trimmed := strings.TrimSuffix(spelled, zero); trimmed != spelled && (strings.HasSuffix(trimmed, "m") || strings.HasSuffix(trimmed, "h")) {
			spelled = trimmed
		}
	}
	return spelled
}

// verify streams a verification or recipe-detection job into a job output view.
func (p *page) verify(title string, request *verifyv1.RunRequest) tea.Cmd {
	request.Profile, request.SessionId, request.Folder, request.Port = p.profile, p.session, p.folder, int32(p.port)
	request.Timeout, request.ReadyTimeout = p.limit.Seconds(), p.wait.Seconds()
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		stream, err := p.service.Run(p.kit.Env.Ctx, request)
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		// A stream ending without a Report event indicates premature termination.
		reported := false
		outcome := tui.Stream(stream.Receive, func(event *verifyv1.RunEvent, outcome *tui.Outcome) {
			switch kind := event.GetKind().(type) {
			case *verifyv1.RunEvent_Status:
				out.Status(render.CleanLine(kind.Status))
			case *verifyv1.RunEvent_Report:
				reported = true
				if request.GetDetectOnly() {
					showRecipe(out, kind.Report)
					if saved := render.CleanLine(kind.Report.GetRecipe().GetSaved()); saved != "" {
						outcome.Made, outcome.MadeWhat = saved, "recipe"
					}
					return
				}
				showReport(out, kind.Report)
				outcome.Problems, outcome.Note = !kind.Report.GetOk(), "Every step passed."
				if outcome.Problems {
					outcome.Note = "Not every step passed."
				}
			}
		})
		if outcome.Err == nil && !reported {
			outcome.Err = errors.New("The server closed the stream before returning a verification report.")
		}
		return outcome
	}, nil)
}

// showRecipe renders the project summary, recipe command table, and detection evidence.
func showRecipe(out tui.Output, report *verifyv1.Report) {
	r := report.GetRecipe()
	out.Line(render.CleanLine(verifytools.Described(r.GetName(), report.GetRoot(), r.GetManifest()))+".", tui.ToneStep)
	rows := recipeTable(r.GetBootstrap(), r.GetBuild(), r.GetTest(), r.GetStart(), int(r.GetPort()), r.GetReadinessPath())
	if len(rows) == 0 {
		out.Line("No commands configured.", tui.ToneWarn)
	} else {
		out.Table(recipeColumns, rows)
	}
	if evidence := r.GetEvidence(); len(evidence) > 0 {
		out.Line("Found", tui.ToneStep)
		for _, line := range evidence {
			out.Line(render.CleanLine(line), tui.ToneDim)
		}
	}
}

// showReport renders phase results, readiness probe status, and failure output tails.
func showReport(out tui.Output, report *verifyv1.Report) {
	r := report.GetRecipe()
	out.Line(render.CleanLine(verifytools.Described(r.GetName(), report.GetRoot(), r.GetManifest()))+".", tui.ToneStep)
	if saved := render.CleanLine(r.GetSaved()); saved != "" {
		out.Line("Saved recipe to "+saved+".", tui.ToneGood)
	}
	var rows [][]string
	for _, phase := range report.GetPhases() {
		rows = append(rows, stepCells(phase.GetPhase(), phase.GetOk(), phase.GetTimedOut(), phase.GetSeconds(), phase.GetCommand()))
	}
	ready := report.GetReadiness()
	if ready != nil {
		rows = append(rows, stepCells("start", ready.GetReady(), false, ready.GetSeconds(), r.GetStart()))
	}
	if len(rows) == 0 {
		out.Line("No step ran.", tui.ToneWarn)
	} else {
		out.Table(runColumns, rows)
	}
	if ready != nil {
		tone := tui.ToneGood
		if !ready.GetReady() {
			tone = tui.ToneBad
		}
		out.Line(render.CleanLine(verifytools.Answered(ready.GetUrl(), ready.GetReady(), ready.GetStatus(), ready.GetError())), tone)
	}
	for _, phase := range report.GetPhases() {
		if !phase.GetOk() {
			tail(out, "Last lines of "+render.CleanLine(strings.ToLower(verifytools.Word(phase.GetPhase())))+", "+render.CleanLine(phase.GetCommand()), phase.GetTail())
		}
	}
	if ready != nil && !ready.GetReady() {
		tail(out, "Last lines of the app", ready.GetTail())
	}
}

// tail renders non-empty output lines under heading.
func tail(out tui.Output, heading, text string) {
	lines := toolsapp.Text(text)
	if len(lines) == 0 {
		return
	}
	out.Line(render.CleanLine(heading), tui.ToneStep)
	for _, line := range lines {
		out.Line(line, tui.ToneDim)
	}
}
