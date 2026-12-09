package app

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	configapp "github.com/nickheyer/icebath/v2/internal/config/app"
	curatorconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
	curatorv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/curator/v1/curatorv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// drawable returns text from the skills, the curator's runs and its merge pass, the change ledger or a snapshot that is safe to draw with
// its line breaks kept. term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen or hide a
// line behind a carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG
// characters a terminal never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// plainAll returns each of the texts as plain makes it
func plainAll(texts []string) []string {
	out := make([]string, len(texts))
	for i, text := range texts {
		out[i] = plain(text)
	}
	return out
}

// Page headings
const (
	runGroup     = "Run"
	historyGroup = "History"
	cleanGroup   = "Cleanup"
	optionsGroup = "Options"
)

// Changes the list of changes reads at a time, the older ones read on asking
const changesPage = 200

// The Curator page for one profile, and the state every view inside it reads
type page struct {
	kit      *tui.Kit
	service  curatorv1connect.CuratorServiceClient
	settings configv1connect.ConfigServiceClient
	profile  string
	hub      *cards.Hub
	root     *cards.List
	options  *configapp.Rows
	views    cards.Watched
	state    *curatorv1.StateResponse
	loaded   bool
	err      error
	markdown *render.Markdown
	// gen moves each time a reading is shown and keys the cached view rows, and named maps the skills in that state by name
	gen   int
	named map[string]*curatorv1.Skill
	// asked counts the state readings requested, and only the latest is shown. thens are the callbacks to run once it is shown, from the
	// latest reading and every reading before it
	asked int
	thens []func() tea.Cmd
}

// First view row: a job, an option, or the advanced options row
type row struct {
	group    string
	job      *job
	setting  *configv1.Setting
	advanced bool
}

// Something a row does: its name, what it shows or does, and the word on its button
type job struct {
	title, value, about, verb string
	run                       func(l *cards.List) tea.Cmd
	// lines are the detail lines above about, such as the latest run on the Runs row. Most jobs leave them empty
	lines []string
}

func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.markdown = render.NewMarkdown()
	var shown []row
	// Rows and cells as last given to the list, with the state generation and the theme they were made for. The same cells come back while
	// they read the same, so the list keeps what it measured and painted
	var made struct {
		ok    bool
		gen   int
		look  theme.ID
		rows  []row
		cells [][]string
	}
	same := func(a, b []string) bool { return slices.Equal(a, b) }
	p.root = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Curator",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen,
		Context: cards.HubContext,
		Primary: "hub.use",
		Status:  p.status,
		Columns: configapp.Columns,
		Rows: func() [][]string {
			rows := p.rows()
			cells := make([][]string, len(rows))
			for i, r := range rows {
				switch {
				case r.job != nil:
					cells[i] = []string{r.job.title, render.Dim(r.job.value, t), r.job.about}
				case r.setting != nil:
					cells[i] = p.options.Cells(r.setting)
				default:
					cells[i], _, _ = p.options.OwnAdvanced(curatorconfig.Key)
				}
			}
			if look := p.kit.Env.Theme.ID(); !made.ok || made.gen != p.gen || made.look != look || !slices.EqualFunc(cells, made.cells, same) {
				made.ok, made.gen, made.look, made.rows, made.cells = true, p.gen, look, rows, cells
			}
			shown = made.rows
			return made.cells
		},
		Group: func(i int) string { return shown[i].group },
		Words: func(i int) string {
			if j := shown[i].job; j != nil {
				return j.about
			}
			return ""
		},
		Detail: func(i int) []string {
			switch r := shown[i]; {
			case r.job != nil:
				return append(append([]string(nil), r.job.lines...), r.job.about+".")
			case r.setting != nil:
				return p.options.Detail(r.setting)
			}
			return nil
		},
		Facts: func(i int) []render.Fact { return p.options.Facts(shown[i].setting) },
		Empty: func() string { return tui.Waiting(p.loaded, p.err, "") },
		Free:  map[string]bool{"hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return []wm.Hint{{Action: "hub.refresh", Label: "refresh"}}
			}
			switch r := shown[i]; {
			case r.job != nil:
				return []wm.Hint{{Action: "hub.use", Label: r.job.verb}}
			case r.setting != nil:
				return p.options.Hints(r.setting)
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				switch r := shown[i]; {
				case r.job != nil:
					return r.job.run(l)
				case r.setting != nil:
					return p.options.Change(r.setting)
				}
				_, open, _ := p.options.OwnAdvanced(curatorconfig.Key)
				return open()
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if setting := shown[i].setting; setting != nil {
					return p.options.Reset(l, setting)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd { return p.refresh() },
		},
	})
	p.root.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.root)
	p.hub = hub
	p.options = configapp.NewRows(p.kit, hub, p.settings, p.profile)
	p.watch(p.root)
	p.hub.Busy("Reading the curator...")
	// The state and the options are read side by side, and the page reaches its target once both reads end, as long as the state read
	// worked
	both := 2
	reach := func() tea.Cmd {
		if both--; both > 0 || p.err != nil {
			return nil
		}
		return p.reach(target)
	}
	return tea.Batch(cmd, p.load(reach), p.options.Load(reach))
}

// Reads the state and the options again, and shows a busy note until the state is read
func (p *page) refresh() tea.Cmd {
	p.hub.Busy("Reading the curator again...")
	return tea.Batch(p.load(func() tea.Cmd {
		if p.hub.Waiting() {
			p.hub.Quiet()
		}
		return nil
	}), p.options.Load(nil))
}

// status returns the frame's trailer: whether the curator is running, off or paused, or when it runs next.
func (p *page) status() string {
	if p.state == nil {
		return ""
	}
	next := p.state.GetNextRun()
	switch {
	case p.state.GetRunning():
		return "Running now"
	case !p.state.GetEnabled():
		return "Off, runs only when you start it"
	case p.state.GetPaused():
		return "Paused, runs only when you start it"
	case next != nil && next.AsTime().After(time.Now()):
		return "Runs next " + when(next.AsTime()) + ", once you are away"
	}
	return "Runs once you are away"
}

// latest returns the Runs row's detail lines: what the latest run did, and when the curator last ran for real when the latest was a
// preview. It returns nothing before the first run.
func (p *page) latest() []string {
	t := p.kit.Env.Theme
	history := p.state.GetHistory()
	if len(history) == 0 {
		return nil
	}
	latest := history[0]
	lines := []string{render.Dim(kindOf(latest)+" "+when(latest.GetStarted().AsTime())+": "+strs.Sentence(plain(latest.GetSummary())), t)}
	if last := p.state.GetLastRun(); latest.GetPreview() && last != nil {
		lines = append(lines, render.Dim("Last ran "+when(last.AsTime())+".", t))
	}
	return lines
}

func (p *page) rows() []row {
	if !p.loaded || p.err != nil {
		return nil
	}
	var rows []row
	for _, group := range []struct {
		name string
		jobs []*job
	}{{runGroup, p.runJobs()}, {historyGroup, p.historyJobs()}, {cleanGroup, p.cleanJobs()}} {
		for _, j := range group.jobs {
			rows = append(rows, row{group: group.name, job: j})
		}
	}
	everyday, rare := p.options.Own(curatorconfig.Key)
	_, _, apart := p.options.OwnAdvanced(curatorconfig.Key)
	if !apart {
		everyday = append(everyday, rare...)
	}
	for _, setting := range everyday {
		rows = append(rows, row{group: optionsGroup, setting: setting})
	}
	if apart {
		rows = append(rows, row{group: optionsGroup, advanced: true})
	}
	return rows
}

func (p *page) runJobs() []*job {
	var jobs []*job
	if p.state.GetRunning() {
		jobs = append(jobs, &job{title: "Stop", about: "Stop the current run and keep the changes it made", verb: "stop",
			run: func(*cards.List) tea.Cmd { return p.stop() }})
	} else {
		jobs = append(jobs, &job{title: "Run", about: "Tidy the skills now, whether or not a run is due", verb: "run", run: func(l *cards.List) tea.Cmd {
			text := "Run the curator now?"
			if p.state.GetConsolidate() {
				text = "Run the curator now? A model then merges skills that overlap, which takes a while and costs tokens."
			}
			l.Confirm(cards.Question{Text: text, Verb: "Run"}, func() tea.Cmd { return p.run(false) })
			return nil
		}}, &job{title: "Preview", about: "See what a run would do, changing nothing", verb: "preview",
			run: func(*cards.List) tea.Cmd { return p.run(true) }})
	}
	if p.state.GetPaused() {
		jobs = append(jobs, &job{title: "Resume", about: "Let the curator run on its own again", verb: "resume",
			run: func(*cards.List) tea.Cmd { return p.pause(false) }})
	} else {
		jobs = append(jobs, &job{title: "Pause", about: "Keep the curator from running on its own until you resume it", verb: "pause",
			run: func(*cards.List) tea.Cmd { return p.pause(true) }})
	}
	return append(jobs, &job{title: "Skills", value: strconv.Itoa(len(p.state.GetSkills())), about: "Pin, lock, archive or bring back each skill",
		verb: "open", run: func(*cards.List) tea.Cmd { return p.skills() }})
}

func (p *page) historyJobs() []*job {
	return []*job{
		{title: "Runs", value: strconv.Itoa(len(p.state.GetHistory())), about: "Each run's changes, and undoing a run", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.runs() }, lines: p.latest()},
		{title: "Changes", about: "Every change to your skills, by whom, and taking one back", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.changes("") }},
		{title: "Snapshots", about: "Restore skill snapshots taken before runs", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.snapshots() }},
	}
}

func (p *page) cleanJobs() []*job {
	return []*job{
		{title: "Archive", about: "Archive the skills nobody used for a while", verb: "choose",
			run: func(*cards.List) tea.Cmd { return p.prune(false) }},
		{title: "Delete", about: "Delete the skills archived long ago, for good", verb: "choose",
			run: func(*cards.List) tea.Cmd { return p.prune(true) }},
	}
}

// reach opens the target named when the page opened: a run, a preview, a stop, a pause or resume, a list inside the page, a cleanup, an
// act on a skill or a skill page. Any other target filters the first view
func (p *page) reach(target string) tea.Cmd {
	target = strings.TrimSpace(target)
	switch strings.ToLower(target) {
	case "":
		return nil
	case "run":
		return p.run(false)
	case "preview":
		return p.run(true)
	case "stop":
		return p.stop()
	case "pause":
		return p.pause(true)
	case "resume":
		return p.pause(false)
	case "skills":
		return p.skills()
	case "runs":
		return p.runs()
	case "changes":
		return p.changes("")
	case snapshotsArg:
		return p.snapshots()
	case "archive":
		return p.prune(false)
	case "delete":
		return p.prune(true)
	}
	verb, name, _ := strings.Cut(target, " ")
	if name = strings.TrimSpace(name); name != "" {
		// A Settings search opens a skill page with the target "skill <name>", for any skill name
		if strings.EqualFold(verb, "skill") {
			return p.skillPage(name)
		}
		if change := p.act(name, strings.ToLower(verb)); change != nil {
			return p.call("Saving...", change)
		}
	}
	if p.skill(target) != nil {
		return p.skillPage(target)
	}
	p.root.Filter(target)
	return nil
}

// load reads the curator's state and shows it on every view, then runs then. The options are read with the page and on refresh, because
// nothing the curator does changes them. Reads asked for while one is in flight can end in any order, so only the last read asked for is
// shown, and the other reads' thens run after it. A failed read raises its reason as a toast.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	mine := p.asked
	if then != nil {
		p.thens = append(p.thens, then)
	}
	request := &curatorv1.StateRequest{Profile: p.profile}
	return tui.Async(func() func() tea.Cmd {
		response, err := p.service.State(p.kit.Env.Ctx, request)
		return func() tea.Cmd {
			if mine != p.asked {
				return nil
			}
			// The first reading stops its spinner, and leaves any note shown since then
			if !p.loaded && p.hub.Waiting() {
				p.hub.Quiet()
			}
			p.loaded, p.err = true, err
			if err == nil {
				p.state = response
				p.named = make(map[string]*curatorv1.Skill, len(response.GetSkills()))
				for _, s := range response.GetSkills() {
					if _, known := p.named[s.GetName()]; !known {
						p.named[s.GetName()] = s
					}
				}
			}
			p.gen++
			p.views.Refresh()
			thens := p.thens
			p.thens = nil
			cmds := make([]tea.Cmd, 0, len(thens)+1)
			if err != nil {
				cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
			}
			for _, then := range thens {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// Runs a change and reads the page again. The busy note stays until the page shows the result, then says what the change did
func (p *page) call(busy string, call func() (*curatorv1.ChangeResponse, error)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(response *curatorv1.ChangeResponse) tea.Cmd {
		return p.load(func() tea.Cmd { return p.hub.Done(response.GetMessage()) })
	})
}

func (p *page) pause(paused bool) tea.Cmd {
	return p.call("Saving...", func() (*curatorv1.ChangeResponse, error) {
		return p.service.Pause(p.kit.Env.Ctx, &curatorv1.PauseRequest{Profile: p.profile, Paused: paused})
	})
}

func (p *page) stop() tea.Cmd {
	return p.call("Stopping...", func() (*curatorv1.ChangeResponse, error) {
		return p.service.Stop(p.kit.Env.Ctx, &curatorv1.StopRequest{Profile: p.profile})
	})
}

// Runs the curator, or a preview of it, on a job page that shows each step as it happens and what the run did once it ended, the merge
// pass's own words last. The run goes on to its end when the page is closed
func (p *page) run(preview bool) tea.Cmd {
	title := "Curator run"
	if preview {
		title = "Curator preview"
	}
	return p.kit.Job(p.hub, title, func(out tui.Output) tui.Outcome {
		stream, err := p.service.Run(p.kit.Env.Ctx, &curatorv1.RunRequest{Profile: p.profile, Preview: preview})
		if err != nil {
			return tui.Outcome{Err: err}
		}
		defer stream.Close()
		ended, begun := false, false
		outcome := tui.Stream(stream.Receive, func(event *curatorv1.RunEvent, outcome *tui.Outcome) {
			// Once the run began, the page under the job reads it as running, so Stop is there when the job page is closed
			if !begun {
				begun = true
				p.kit.Apply(func() tea.Cmd { return p.load(nil) })
			}
			if runEvent(out, event, outcome) {
				ended = true
			}
		})
		if !ended && outcome.Err == nil {
			outcome.Err = errors.New("The server stopped answering before the run ended. The run continues on the server, and Runs shows it when it ends.")
		}
		return outcome
	}, func() tea.Cmd { return p.load(nil) })
}

// runEvent shows one event of a run on its job page: a step's line, the status, or at the end what the run did, whether it was put back,
// the merge pass's own words and the run's summary or failure as the outcome. It reports whether the event ended the run. The run quotes
// skill names, descriptions and the merge model's words, so each reads safe to draw
func runEvent(out tui.Output, event *curatorv1.RunEvent, outcome *tui.Outcome) bool {
	switch kind := event.GetKind().(type) {
	case *curatorv1.RunEvent_Line:
		out.Line(drawable(kind.Line.GetText()), runTone(kind.Line.GetTone()))
	case *curatorv1.RunEvent_Status:
		out.Status(plain(kind.Status))
	case *curatorv1.RunEvent_Done:
		run := kind.Done
		if facts := report(run); len(facts) > 0 {
			out.Line("", tui.TonePlain)
			out.Facts(facts)
		}
		if run.GetUndone() {
			out.Line(undone, tui.TonePlain)
		}
		if words := strings.TrimSpace(drawable(run.GetWords())); words != "" {
			out.Line(mergeSaid, tui.ToneStep)
			out.Markdown(words)
		}
		outcome.Note = plain(run.GetSummary())
		if failure := run.GetFailure(); failure != "" {
			outcome.Note, outcome.Problems = strs.Full(drawable(failure)), true
		}
		return true
	}
	return false
}

// How the job page shows a line of a run
func runTone(tone curatorv1.Tone) tui.Tone {
	switch tone {
	case curatorv1.Tone_TONE_GOOD:
		return tui.ToneGood
	case curatorv1.Tone_TONE_WARN:
		return tui.ToneWarn
	case curatorv1.Tone_TONE_BAD:
		return tui.ToneBad
	}
	return tui.TonePlain
}

// undone is the line under a run's report after all its changes were put back, and mergeSaid is the heading for its merge pass output.
const undone, mergeSaid = "Everything it did was put back.", "Merge pass output"

// report returns what a run did, skill by skill, as labeled values that the run page and the end of its job both show. Each shows the
// run's summary, failure and undoing in its own place. Every skill name reads safe to draw.
func report(run *curatorv1.Run) []render.Fact {
	verb := func(done, would string) string {
		if run.GetPreview() {
			return would
		}
		return done
	}
	var merges []string
	for _, merge := range run.GetMerges() {
		merges = append(merges, plain(merge.GetFrom())+" into "+plain(merge.GetInto()))
	}
	return []render.Fact{{Label: verb("Marked stale", "To mark stale"), Value: strs.And(plainAll(run.GetStale()))},
		{Label: "Back in use", Value: strs.And(plainAll(run.GetRevived()))},
		{Label: verb("Archived", "To archive"), Value: strs.And(plainAll(run.GetArchived()))},
		{Label: verb("Deleted from the archive", "To delete from the archive"), Value: strs.And(plainAll(run.GetDeleted()))},
		{Label: verb("Merged", "To merge"), Value: strs.And(merges)},
		{Label: verb("Created", "To create"), Value: strs.And(plainAll(run.GetCreated()))},
		{Label: verb("Changed", "To change"), Value: strs.And(plainAll(run.GetChanged()))}}
}

// kindOf words a run as the verb that starts a sentence about it: Ran or Previewed
func kindOf(run *curatorv1.Run) string {
	if run.GetPreview() {
		return "Previewed"
	}
	return "Ran"
}

// When something happened or happens, as words that follow a verb: just now, 3 hours ago, in 5 hours, or on the day and time
func when(at time.Time) string {
	switch d := time.Until(at); {
	case d > -time.Minute && d <= 0:
		return "just now"
	case d > 0 && d < time.Minute:
		return "in a moment"
	case d <= -24*time.Hour || d >= 24*time.Hour:
		return "on " + strs.Relative(at)
	}
	return strs.Relative(at)
}

// runs lists the curator runs, newest first: enter reads what one did
func (p *page) runs() tea.Cmd {
	t := p.kit.Env.Theme
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Runs",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":runs",
		Context: cards.HubContext,
		Primary: "hub.use",
		// The frame's trailer counts the real runs, previews aside.
		Status: func() string {
			if n := int(p.state.GetRuns()); n > 0 {
				return strs.Count(n, "run") + " so far"
			}
			return ""
		},
		Empty:   func() string { return "No runs yet." },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows:    func() [][]string { return runRows(p.state.GetHistory(), t) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.state.GetHistory()) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "read"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if history := p.state.GetHistory(); i < len(history) {
					return p.runPage(history[i].GetId())
				}
				return nil
			},
		},
	})
	p.watch(view)
	return p.hub.Push(view)
}

// runRows returns a row for each run: when it started, what kind of run it was and its summary, safe to draw
func runRows(history []*curatorv1.Run, t theme.Theme) [][]string {
	var rows [][]string
	for _, run := range history {
		kind := "Run"
		switch {
		case run.GetPreview():
			kind = "Preview"
		case run.GetUndone():
			kind = render.Dim("Restore", t)
		}
		rows = append(rows, []string{strs.When(run.GetStarted().AsTime()), kind, plain(run.GetSummary())})
	}
	return rows
}

func (p *page) find(id string) *curatorv1.Run {
	for _, run := range p.state.GetHistory() {
		if run.GetId() == id {
			return run
		}
	}
	return nil
}

// runPage opens a page for one run: what it did, how long it took, what the merge pass said, and putting it back
func (p *page) runPage(id string) tea.Cmd {
	return p.hub.Push(p.runView(id))
}

// runView returns the page for one run. The run's summary, failure, snapshot and the merge pass's words read safe to draw
func (p *page) runView(id string) *cards.Page {
	t := p.kit.Env.Theme
	width, rendered, words := 0, []string(nil), ""
	title := "Run, "
	if p.find(id).GetPreview() {
		title = "Preview, "
	}
	return cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   title + strs.When(p.find(id).GetStarted().AsTime()),
		Key:     Screen + ":run",
		Context: cards.HubContext,
		Lines: func(w int) []string {
			run := p.find(id)
			if run == nil {
				return []string{render.Warm("That run is no longer in the history.", t)}
			}
			took := ""
			if started, ended := run.GetStarted(), run.GetEnded(); started != nil && ended != nil {
				took = strs.Rounded(ended.AsTime().Sub(started.AsTime()))
			}
			var notes []string
			if run.GetUndone() {
				notes = append(notes, undone)
			}
			if failure := run.GetFailure(); failure != "" {
				notes = append(notes, render.Warm(t.Glyphs.Warn+" "+strs.Full(drawable(failure)), t))
			}
			if snap := run.GetSnapshot(); snap != "" {
				notes = append(notes, render.Dim("The snapshot "+plain(snap)+" saved your skills from before the run, and shows what it changed.", t))
			}
			var said []string
			if text := strings.TrimSpace(drawable(run.GetWords())); text != "" {
				if w != width || text != words || rendered == nil {
					width, words = w, text
					rendered = p.markdown.Lines(text, w, t)
				}
				said = render.Section(mergeSaid, rendered, t)
			}
			facts := render.Facts(append(report(run), render.Fact{Label: "Took", Value: took}), w, t)
			return render.Blocks([]string{drawable(run.GetSummary())}, facts, notes, said)
		},
		Hints: func(*cards.Page) []wm.Hint {
			run := p.find(id)
			hints := []wm.Hint{}
			if run.GetSnapshot() != "" {
				hints = append(hints, wm.Hint{Action: "hub.use", Label: "snapshot"})
			}
			if run == nil || run.GetPreview() || run.GetUndone() || !p.state.GetLogged() {
				return hints
			}
			return append(hints, wm.Hint{Action: "hub.remove", Label: "restore"})
		},
		Actions: map[string]func(*cards.Page) tea.Cmd{
			"hub.use": func(*cards.Page) tea.Cmd {
				if snap := p.find(id).GetSnapshot(); snap != "" {
					return p.snapshotPage(snap, nil)
				}
				return nil
			},
			"hub.remove": func(pg *cards.Page) tea.Cmd {
				run := p.find(id)
				if run == nil || run.GetPreview() || run.GetUndone() || !p.state.GetLogged() {
					return nil
				}
				pg.Confirm(cards.Question{Text: "Undo every change the run made " + strs.On(run.GetStarted().AsTime()) + "? Skills it archived come " +
					"back and merges are undone.", Verb: "Restore"}, func() tea.Cmd {
					return p.call("Putting back...", func() (*curatorv1.ChangeResponse, error) {
						return p.service.Undo(p.kit.Env.Ctx, &curatorv1.UndoRequest{Profile: p.profile, Id: id})
					})
				})
				return nil
			},
		},
	})
}

// skills lists the profile skills under their state headings: enter opens a skill page
func (p *page) skills() tea.Cmd {
	t := p.kit.Env.Theme
	order := map[string]int{skills.StateActive: 0, skills.StateStale: 1, skills.StateArchived: 2}
	// The skills sorted by state heading and then by name, with the search words and detail for each, made once for each state reading
	// and each theme. Then the rows as last given to the list, the rows with a last-used cell that follows the clock, and the second those
	// cells were last made
	var (
		shown   []*curatorv1.Skill
		words   []string
		details [][]string
		rows    [][]string
		moving  []int
		made    struct {
			ok   bool
			gen  int
			look theme.ID
			at   int64
		}
	)
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Skills",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":skills",
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			now := time.Now()
			if look := p.kit.Env.Theme.ID(); !made.ok || made.gen != p.gen || made.look != look {
				shown = slices.Clone(p.state.GetSkills())
				slices.SortStableFunc(shown, func(a, b *curatorv1.Skill) int {
					return cmp.Or(cmp.Compare(order[a.GetState()], order[b.GetState()]), cmp.Compare(a.GetName(), b.GetName()))
				})
				rows, words, details, moving = make([][]string, len(shown)), make([]string, len(shown)), make([][]string, len(shown)), nil
				for i, s := range shown {
					rows[i], details[i] = skillRow(s, t)
					words[i] = s.GetDescription() + " " + s.GetProvenance()
					// A use a day ago or more reads as its day, which the clock never changes
					if last := s.GetLastActive(); last != nil && now.Sub(last.AsTime()) < 24*time.Hour {
						moving = append(moving, i)
					}
				}
				made.ok, made.gen, made.look, made.at = true, p.gen, look, now.Unix()
				return rows
			}
			// The last-used cells are worded again once a second, and the list gets the same rows while none of them changed
			if second := now.Unix(); second != made.at {
				made.at = second
				var next [][]string
				for _, i := range moving {
					if said := usedWords(shown[i]); said != rows[i][2] {
						if next == nil {
							next = slices.Clone(rows)
						}
						next[i] = []string{rows[i][0], rows[i][1], said}
					}
				}
				if next != nil {
					rows = next
				}
			}
			return rows
		},
		Group:  func(i int) string { return stateTitle(shown[i].GetState()) },
		Words:  func(i int) string { return words[i] },
		Detail: func(i int) []string { return details[i] },
		Empty:  func() string { return "No skills yet." },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(shown) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd { return p.skillPage(shown[i].GetName()) },
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return p.hub.Push(view)
}

// skillRow returns a skill's row on the skills list, its name, its marks and how it was used, and the detail with its description and
// where it comes from. The name and the description read safe to draw
func skillRow(s *curatorv1.Skill, t theme.Theme) ([]string, []string) {
	detail := []string{render.Dim(provenanceWords(s), t)}
	if about := strs.Full(drawable(s.GetDescription())); about != "" {
		detail = []string{about, render.Dim(provenanceWords(s), t)}
	}
	return []string{plain(s.GetName()), marks(s), usedWords(s)}, detail
}

// skill returns the skill with the name as last read, or nil
func (p *page) skill(name string) *curatorv1.Skill { return p.named[name] }

// skillPage opens one skill's page: its About row, with the skill's description, its use and the curator's permissions in the detail pane,
// then the acts that change them.
func (p *page) skillPage(name string) tea.Cmd {
	view := p.skillView(name)
	p.watch(view)
	return p.hub.Push(view)
}

// skillView returns one skill's page, under the skill's name safe to draw
func (p *page) skillView(name string) *cards.List {
	t := p.kit.Env.Theme
	var acts []*job
	return cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   plain(name),
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":skill:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {Flex: 1}},
		Rows: func() [][]string {
			acts = p.skillActs(name)
			rows := make([][]string, len(acts))
			for i, a := range acts {
				rows[i] = []string{a.title, a.about}
				if a.run == nil {
					rows[i][1] = render.Dim(a.about, t)
				}
			}
			return rows
		},
		Detail: func(i int) []string {
			if acts[i].run == nil {
				return acts[i].lines
			}
			return []string{acts[i].about + "."}
		},
		Empty: func() string { return "Skill not found: " + plain(name) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(acts) || acts[i].run == nil {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: acts[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(acts) || acts[i].run == nil {
					return nil
				}
				return acts[i].run(l)
			},
		},
	})
}

// skillActs returns a skill's page rows: the About row, which runs nothing and has detail lines with the skill's description, its use and
// whether it is pinned or locked, then what can be done with the skill now.
func (p *page) skillActs(name string) []*job {
	s := p.skill(name)
	if s == nil {
		return nil
	}
	act := func(title, about, verb string) *job {
		return &job{title: title, about: about, verb: verb, run: func(*cards.List) tea.Cmd { return p.call("Saving...", p.act(name, verb)) }}
	}
	var lines []string
	if about := strs.Full(drawable(s.GetDescription())); about != "" {
		lines = append(lines, about)
	}
	lines = append(lines, render.Dim(stateTitle(s.GetState())+". "+strs.Capital(activity(s))+". "+provenanceWords(s), p.kit.Env.Theme))
	if s.GetPinned() {
		lines = append(lines, "Pinned, so the curator never changes it.")
	}
	if s.GetLocked() {
		lines = append(lines, "Locked: the agent can't change it.")
	}
	state := stateTitle(s.GetState())
	if marked := marks(s); marked != "" {
		state += ", " + marked
	}
	acts := []*job{{title: "About", about: state, lines: lines}}
	if s.GetState() == skills.StateArchived {
		acts = append(acts, act("Restore", "Bring the skill back from the archive", "restore"))
	} else {
		if s.GetEligible() {
			if s.GetPinned() {
				acts = append(acts, act("Unpin", "Let the curator tend this skill again", "unpin"))
			} else {
				acts = append(acts, act("Pin", "Keep the curator from archiving or merging this skill", "pin"))
			}
		}
		if s.GetLocked() {
			acts = append(acts, act("Unlock", "Let the agent change this skill again", "unlock"))
		} else {
			acts = append(acts, act("Lock", "Keep the agent from changing this skill", "lock"))
		}
		if s.GetEligible() && !s.GetTended() {
			acts = append(acts, act("Adopt", "Let the curator maintain this skill like the skills the agent wrote", "adopt"))
		}
		if s.GetEligible() && !s.GetPinned() {
			acts = append(acts, &job{title: "Archive", about: "Move the skill to the archive, where it can be restored", verb: "archive",
				run: func(l *cards.List) tea.Cmd {
					l.Confirm(archiving(s), func() tea.Cmd { return p.call("Saving...", p.act(name, "archive")) })
					return nil
				}})
		}
	}
	return append(acts, &job{title: "Changes", about: "Every change to this skill, and taking one back", verb: "open",
		run: func(*cards.List) tea.Cmd { return p.changes(name) }})
}

// archiving is the question asked along the bottom of a skill's page before the skill goes to the archive
func archiving(s *curatorv1.Skill) cards.Question {
	text := "Archive " + plain(s.GetName()) + "? You can restore it here."
	if s.GetNeeded() {
		text = "Archive " + plain(s.GetName()) + "? A scheduled job, a bundle or every session loads it and then finds it gone. You can restore it here."
	}
	return cards.Question{Text: text, Verb: "Archive"}
}

// act returns the curator call for an act on the skill, picked by its verb: pin, unpin, lock, unlock, adopt, archive or restore. Any
// other verb gives nil
func (p *page) act(name, verb string) func() (*curatorv1.ChangeResponse, error) {
	ctx := p.kit.Env.Ctx
	skill := &curatorv1.SkillRequest{Profile: p.profile, Name: name}
	switch verb {
	case "pin", "unpin":
		return func() (*curatorv1.ChangeResponse, error) {
			return p.service.Pin(ctx, &curatorv1.PinRequest{Profile: p.profile, Name: name, Pinned: verb == "pin"})
		}
	case "lock", "unlock":
		return func() (*curatorv1.ChangeResponse, error) {
			return p.service.Lock(ctx, &curatorv1.LockRequest{Profile: p.profile, Name: name, Locked: verb == "lock"})
		}
	case "adopt":
		return func() (*curatorv1.ChangeResponse, error) { return p.service.Adopt(ctx, skill) }
	case "archive":
		return func() (*curatorv1.ChangeResponse, error) { return p.service.Archive(ctx, skill) }
	case "restore":
		return func() (*curatorv1.ChangeResponse, error) { return p.service.Restore(ctx, skill) }
	}
	return nil
}

// The changes to the skills, or to one skill, newest first, the older ones read on asking: enter takes one back after a question
func (p *page) changes(skill string) tea.Cmd {
	t := p.kit.Env.Theme
	var changes []*curatorv1.Change
	// How many changes are asked for, and how many were asked for by the reading shown
	loaded, limit, shownLimit := false, changesPage, changesPage
	var failure error
	title := "Changes"
	if skill != "" {
		title = "Changes to " + plain(skill)
	}
	// More changes than were read may be there
	older := func() bool { return loaded && failure == nil && len(changes) >= limit }
	var view *cards.List
	// asked counts the readings requested, and only the latest is shown. answers counts the readings shown, thens are the callbacks to run
	// once the latest is shown, and busied reports whether a reading showed a busy note since the last reading was shown
	var (
		asked, answers int
		thens          []func() tea.Cmd
		busied         bool
	)
	read := func(busy string, then func() tea.Cmd) tea.Cmd {
		if busy != "" {
			p.hub.Busy(busy)
			busied = true
		}
		if then != nil {
			thens = append(thens, then)
		}
		asked++
		mine, want := asked, limit
		request := &curatorv1.ChangesRequest{Profile: p.profile, Skill: skill, Limit: int32(want)}
		return tui.Async(func() func() tea.Cmd {
			response, err := p.service.Changes(p.kit.Env.Ctx, request)
			return func() tea.Cmd {
				if mine != asked {
					return nil
				}
				if busied && p.hub.Waiting() {
					p.hub.Quiet()
				}
				busied = false
				cmds := make([]tea.Cmd, 0, len(thens)+1)
				for _, then := range thens {
					cmds = append(cmds, then())
				}
				thens = nil
				// A failed read of older changes keeps the changes shown, and the Older changes row asks for them again
				if err != nil && loaded {
					limit = shownLimit
					answers++
					view.Refresh()
					return tea.Batch(append(cmds, p.hub.Fail(lang.Reason(err)))...)
				}
				loaded, failure = true, err
				if err == nil {
					changes, shownLimit = response.GetChanges(), want
				} else {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
				answers++
				view.Refresh()
				return tea.Batch(cmds...)
			}
		})
	}
	// Cells as last made and the inputs they came from: the readings shown, whether older changes may be read, the theme and the day,
	// since a change time from today is worded differently
	var made struct {
		ok        bool
		answers   int
		older     bool
		look      theme.ID
		year, day int
		cells     [][]string
	}
	view = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   title,
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":changes:" + skill,
		Context: cards.HubContext,
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}, {Flex: 1}},
		Rows: func() [][]string {
			now, more, look := time.Now(), older(), p.kit.Env.Theme.ID()
			if made.ok && made.answers == answers && made.older == more && made.look == look && made.year == now.Year() &&
				made.day == now.YearDay() {
				return made.cells
			}
			rows := make([][]string, len(changes), len(changes)+1)
			for i, c := range changes {
				rows[i] = changeRow(c)
			}
			if more {
				rows = append(rows, []string{"Older changes", "", "", ""})
			}
			made.ok, made.answers, made.older, made.look, made.year, made.day, made.cells = true, answers, more, look, now.Year(), now.YearDay(), rows
			return rows
		},
		Detail: func(i int) []string {
			if i >= len(changes) {
				return []string{"The list shows the newest " + strs.Count(limit, "change") + ". This reads the older ones too."}
			}
			return []string{changeDetail(changes[i])}
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(changes) {
				return nil
			}
			return changeFacts(changes[i])
		},
		Empty: func() string { return tui.Waiting(loaded, failure, "No changes yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i >= 0 && i < len(changes):
				return []wm.Hint{{Action: "hub.use", Label: "undo"}}
			case i == len(changes) && older():
				return []wm.Hint{{Action: "hub.use", Label: "read older"}}
			}
			return []wm.Hint{}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd {
				if i >= len(changes) {
					if !older() {
						return nil
					}
					limit += changesPage
					return read("Reading older changes...", nil)
				}
				c := changes[i]
				l.Confirm(takingBack(c), func() tea.Cmd {
					p.hub.Busy("Taking back...")
					request := &curatorv1.RevertRequest{Profile: p.profile, Id: c.GetId()}
					return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
						return p.service.Revert(p.kit.Env.Ctx, request)
					}, func(response *curatorv1.ChangeResponse) tea.Cmd {
						// The busy note stays until the list shows the change taken back
						return tea.Batch(p.load(nil), read("", func() tea.Cmd { return p.hub.Done(response.GetMessage()) }))
					})
				})
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return tea.Batch(p.hub.Push(view), read("Reading the changes...", nil))
}

// changeRow returns a change's row: when it happened, who made it, what it did and to which skill, each safe to draw
func changeRow(c *curatorv1.Change) []string {
	return []string{strs.When(c.GetWhen().AsTime()), actorWord(c.GetActor()), actionWords(c.GetAction()), plain(c.GetSkill())}
}

// changeDetail returns a change as a sentence: who did what to which skill
func changeDetail(c *curatorv1.Change) string {
	return fmt.Sprintf("%s %s %s.", actorWord(c.GetActor()), actionWords(c.GetAction()), plain(c.GetSkill()))
}

// changeFacts returns a change's labeled values: the skill a merge went into, and how many files the skill had before and after
func changeFacts(c *curatorv1.Change) []render.Fact {
	files := func(n int32) string {
		if n <= 0 {
			return ""
		}
		return strs.Count(int(n), "file")
	}
	return []render.Fact{{Label: "Merged into", Value: plain(c.GetInto())}, {Label: "Files before", Value: files(c.GetBefore())},
		{Label: "Files after", Value: files(c.GetAfter())}}
}

// takingBack is the question asked along the bottom of the changes before a change is taken back
func takingBack(c *curatorv1.Change) cards.Question {
	return cards.Question{Text: "Take back “" + actionWords(c.GetAction()) + " " + plain(c.GetSkill()) + "” of " + strs.When(c.GetWhen().AsTime()) + "?",
		Verb: "Undo"}
}

// prune asks how many days, lists the unused skills an archive would take or the archived skills a deletion would take, and asks
// before it acts
func (p *page) prune(purge bool) tea.Cmd {
	title, verb, days := "Archive", "Archive", p.state.GetArchiveAfter()
	help := "Skills unused for this many days or more, such as 30."
	if purge {
		title, verb, days = "Delete", "Delete", p.state.GetArchiveTtl()
		help = "Skills archived this many days ago or longer, such as 90."
	}
	value := ""
	if days > 0 {
		value = strconv.Itoa(int(days))
	}
	f := p.kit.Flow(p.hub, title)
	return f.Ask("", []cards.Field{{ID: "days", Label: "Days", Kind: cards.FieldNumber, Value: value, Required: true, Help: help}}, "Find",
		func(values map[string]string) tea.Cmd {
			n, err := strconv.Atoi(strings.TrimSpace(values["days"]))
			if err != nil || n < 1 {
				return p.hub.Fail("Type a number of days, such as 30.")
			}
			request := &curatorv1.PruneRequest{Profile: p.profile, Days: int32(n), DryRun: true}
			p.hub.Busy("Finding skills...")
			return tui.Call(p.hub, func() (*curatorv1.PruneResponse, error) { return p.clean(purge, request) }, func(found *curatorv1.PruneResponse) tea.Cmd {
				p.hub.Quiet()
				if len(found.GetNames()) == 0 {
					return tea.Batch(f.End(), p.hub.Done(found.GetMessage()))
				}
				return f.Show(p.matches(f, purge, verb, n, found.GetNames()))
			})
		})
}

func (p *page) clean(purge bool, request *curatorv1.PruneRequest) (*curatorv1.PruneResponse, error) {
	if purge {
		return p.service.Purge(p.kit.Env.Ctx, request)
	}
	return p.service.Prune(p.kit.Env.Ctx, request)
}

// The skills an archive or a deletion takes, with the question before it acts
func (p *page) matches(f *tui.Flow, purge bool, verb string, days int, names []string) wm.Card {
	logged := p.state.GetLogged()
	// The names never change, so their rows are made once and the same rows come back every time
	rows := pruned(names)
	return cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   strs.Count(len(names), "skill"),
		Key:     Screen + ":clean",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			switch {
			case !purge:
				return []string{"These go to the archive, where each can be restored."}
			case logged:
				return []string{"These leave the archive for good. Changes can still bring each one back."}
			}
			return []string{"These leave the archive for good. Changes to skills are not recorded, so nothing brings them back."}
		},
		Columns: []render.Column{{Flex: 1}},
		Rows:    func() [][]string { return rows },
		Hints:   func(*cards.List, int) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: strings.ToLower(verb)}} },
		Free:    map[string]bool{"hub.use": true},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, _ int) tea.Cmd {
				text := "Archive " + strs.Count(len(names), "skill") + "? You can restore them."
				switch {
				case purge && logged:
					text = "Delete " + strs.Count(len(names), "archived skill") + " for good? Changes can still bring each one back."
				case purge:
					text = "Delete " + strs.Count(len(names), "archived skill") + " permanently? They can't be recovered."
				}
				l.Confirm(cards.Question{Text: text, Verb: verb, Deletes: purge}, func() tea.Cmd {
					p.hub.Busy("Working...")
					request := &curatorv1.PruneRequest{Profile: p.profile, Days: int32(days)}
					return tui.Call(p.hub, func() (*curatorv1.PruneResponse, error) { return p.clean(purge, request) },
						func(done *curatorv1.PruneResponse) tea.Cmd {
							// The busy note stays until the page shows what the cleanup did
							return tea.Batch(f.End(), p.load(func() tea.Cmd { return p.hub.Done(done.GetMessage()) }))
						})
				})
				return nil
			},
		},
	})
}

// pruned returns a row for each skill name a cleanup takes, safe to draw
func pruned(names []string) [][]string {
	rows := make([][]string, len(names))
	for i, name := range names {
		rows[i] = []string{plain(name)}
	}
	return rows
}

// curatorPages returns the curator pages a Settings search finds: its lists, and a page for each skill from the last state reading. The
// skill pages are read again in the background, because reading every skill takes time
func curatorPages(kit *tui.Kit, service curatorv1connect.CuratorServiceClient, name string) []tui.Page {
	pages := []tui.Page{
		{Title: "Skills", About: "Pin, lock, archive or bring back each skill", Words: "pin unpin lock unlock adopt archive restore", Argument: "skills"},
		{Title: "Runs", About: "Review or undo curator runs", Words: "history undo", Argument: "runs"},
		{Title: "Changes", About: "Review or undo skill changes", Words: "ledger undo", Argument: "changes"},
		{Title: "Snapshots", About: "Restore skill snapshots taken before runs", Words: "backup rollback restore",
			Argument: snapshotsArg},
	}
	return append(pages, tui.Remembered("curator:"+name, func() []tui.Page { return skillPages(kit, service, name) })...)
}

// skillPages returns a page for each skill in the current state, or nil when the state can't be read
func skillPages(kit *tui.Kit, service curatorv1connect.CuratorServiceClient, name string) []tui.Page {
	state, err := service.State(kit.Env.Ctx, &curatorv1.StateRequest{Profile: name})
	if err != nil {
		return nil
	}
	return statePages(state)
}

// statePages returns a page for each skill in the state, under its name safe to draw, found by its description and opened by its name
func statePages(state *curatorv1.StateResponse) []tui.Page {
	pages := []tui.Page{}
	for _, s := range state.GetSkills() {
		pages = append(pages, tui.Page{Title: plain(s.GetName()), Trail: []string{"Skills"}, About: "A skill", Words: s.GetDescription(),
			Argument: "skill " + s.GetName()})
	}
	return pages
}

// marks words the skill marks: Pinned and Locked
func marks(s *curatorv1.Skill) string {
	var out []string
	if s.GetPinned() {
		out = append(out, "Pinned")
	}
	if s.GetLocked() {
		out = append(out, "Locked")
	}
	return strings.Join(out, ", ")
}

// usedWords words how a skill was used, for its row
func usedWords(s *curatorv1.Skill) string {
	used := "used " + strs.Count(int(s.GetUses()), "time")
	if s.GetUses() == 0 {
		used = "never used"
	}
	if last := s.GetLastActive(); last != nil {
		used += ", last " + when(last.AsTime())
	}
	return used
}

// activity words how often a skill was used, viewed and changed, for its page
func activity(s *curatorv1.Skill) string {
	var counts []string
	for _, count := range []struct {
		verb string
		n    int64
	}{{"used", s.GetUses()}, {"viewed", s.GetViews()}, {"changed", s.GetPatches()}} {
		if count.n > 0 {
			counts = append(counts, count.verb+" "+strs.Count(int(count.n), "time"))
		}
	}
	text := "never used"
	if len(counts) > 0 {
		text = strs.And(counts)
	}
	if last := s.GetLastActive(); last != nil {
		text += ", last " + when(last.AsTime())
	}
	return text
}

// Who a skill comes from, in words, by its provenance
var provenances = map[string]string{"agent": "Written by the agent", "learn": "Made with /learn", "bundled": "Comes with icebath",
	"hub": "Installed from the skill hub", "external": "From an extra skills folder"}

// Who a skill comes from and whether the curator tends it
func provenanceWords(s *curatorv1.Skill) string {
	from := cmp.Or(provenances[s.GetProvenance()], "Custom")
	switch {
	case s.GetNeeded():
		return from + ". A scheduled job, a bundle or every session loads it, so the curator never changes it."
	case s.GetTended():
		return from + ". The curator tends it."
	case s.GetEligible() && s.GetState() != skills.StateArchived:
		return from + ". The curator leaves it alone unless you adopt it."
	}
	return from + ". The curator leaves it alone."
}

func stateTitle(state string) string {
	switch state {
	case skills.StateStale:
		return "Stale"
	case skills.StateArchived:
		return "Archived"
	}
	return "Active"
}

// Who made a change to the skills, as the start of a sentence safe to draw
func actorWord(actor string) string {
	if actor == skills.ActorUser {
		return "You"
	}
	return strs.Capital(plain(actor))
}

// actionWords words what a change to the skills did, as the verb that follows the actor. An action the ledger has no words for reads as
// itself, safe to draw
func actionWords(action string) string {
	wording, _ := skills.Worded(action)
	return plain(wording.Did)
}
