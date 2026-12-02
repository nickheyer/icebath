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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Headings of the page
const (
	runGroup     = "Run"
	historyGroup = "History"
	cleanGroup   = "Cleanup"
	optionsGroup = "Options"
)

// Changes the list of changes reads at a time, the older ones read on asking
const changesPage = 200

// The page of the curator for one profile, and what every view inside it reads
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
	// Generation of the state as last read, moving each time a reading is shown, which the rows of the views are kept by, and the skills
	// of that state by name
	gen   int
	named map[string]*curatorv1.Skill
	// Readings of the state asked for, of which only the last is shown, and what to run once it is, asked of it and of those before it
	asked int
	thens []func() tea.Cmd
}

// Row of the first view: a job, an option, or the row of the advanced options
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
}

func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.markdown = render.NewMarkdown()
	var shown []row
	// Rows and cells as last handed to the list, with the generation of the state and the theme they were made for, handed back as the very
	// cells while they read the same, so the list keeps what it measured and painted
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
		Intro:   p.intro,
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
				return []string{r.job.about + "."}
			case r.setting != nil:
				return p.options.Detail(r.setting, p.root.Cut(i, 2))
			}
			return []string{"Settings of the curator that few people change."}
		},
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
	p.hub.Busy("Reading the curator…")
	// The state and the options are read side by side, and where the page was opened at is reached once both are, as long as the state
	// could be read
	both := 2
	reach := func() tea.Cmd {
		if both--; both > 0 || p.err != nil {
			return nil
		}
		return p.reach(target)
	}
	return tea.Batch(cmd, p.load(reach), p.options.Load(reach))
}

// Reads the state and the options again, the note saying so until the state is read
func (p *page) refresh() tea.Cmd {
	p.hub.Busy("Reading the curator again…")
	return tea.Batch(p.load(func() tea.Cmd {
		if p.hub.Waiting() {
			p.hub.Quiet()
		}
		return nil
	}), p.options.Load(nil))
}

// How the curator stands: on, paused or running, when it ran and what it did, when it runs next
func (p *page) intro() []string {
	t := p.kit.Env.Theme
	lead := "The curator tidies the skills the agent wrote: it marks idle ones stale, archives those nobody used and, when you let it, " +
		"merges skills that overlap."
	if p.state == nil || p.state.GetLogged() {
		lead += " Each run can be put back."
	}
	lines := []string{lead}
	if p.state == nil {
		return lines
	}
	next := p.state.GetNextRun()
	switch {
	case p.state.GetRunning():
		lines = append(lines, render.Warm("Running now.", t))
	case !p.state.GetEnabled():
		lines = append(lines, render.Dim("Off. It runs only when you start it here.", t))
	case p.state.GetPaused():
		lines = append(lines, render.Warm("Paused. It runs only when you start it here, until you resume it.", t))
	case next != nil && next.AsTime().After(time.Now()):
		lines = append(lines, "Runs next "+when(next.AsTime())+", once you have been away a while.")
	default:
		lines = append(lines, "Runs once you have been away a while.")
	}
	if history := p.state.GetHistory(); len(history) > 0 {
		latest := history[0]
		lines = append(lines, render.Dim(kindOf(latest)+" "+when(latest.GetStarted().AsTime())+": "+
			strs.Sentence(latest.GetSummary()), t))
		if last := p.state.GetLastRun(); latest.GetPreview() && last != nil {
			lines = append(lines, render.Dim("Last ran "+when(last.AsTime())+".", t))
		}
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
		jobs = append(jobs, &job{title: "Stop", about: "Stop the run going on now, keeping what it did so far", verb: "stop",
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
		{title: "Runs", value: strconv.Itoa(len(p.state.GetHistory())), about: "What each run did, and putting one back", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.runs() }},
		{title: "Changes", about: "Every change to your skills, by whom, and taking one back", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.changes("") }},
		{title: "Snapshots", about: "Copies of your skills taken before runs, and putting them back", verb: "open",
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

// Goes where the page was opened at: a run, a preview, a stop, a pause, a list inside it, a clean up, an act on a skill or the page of a
// skill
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
		// The page of a skill as a search of Settings opens it, whatever the skill is called
		if strings.EqualFold(verb, "skill") {
			return p.skillPage(name)
		}
		if change := p.act(name, strings.ToLower(verb)); change != nil {
			return p.call("Saving…", change)
		}
	}
	if p.skill(target) != nil {
		return p.skillPage(target)
	}
	p.root.Filter(target)
	return nil
}

// Reads how the curator stands and shows it on every view, then runs then. The options are read with the page and as it is refreshed, as
// nothing the curator does changes them. Readings asked for while one is under way can end in any order, so only the last asked for is
// shown, and what the others were to run after them runs after it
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
			// The spinner of the first reading stops with it, a note said since left as it is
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
			cmds := make([]tea.Cmd, len(thens))
			for i, then := range thens {
				cmds[i] = then()
			}
			return tea.Batch(cmds...)
		}
	})
}

func (p *page) watch(view *cards.List) {
	p.views.Add(view)
	p.options.Watch(view)
}

// Runs a change and reads the page again, the note of the work in flight kept until the page shows what the change made and then saying
// what became of it
func (p *page) call(busy string, call func() (*curatorv1.ChangeResponse, error)) tea.Cmd {
	p.hub.Busy(busy)
	return tui.Call(p.hub, call, func(response *curatorv1.ChangeResponse) tea.Cmd {
		return p.load(func() tea.Cmd { return p.hub.Done(response.GetMessage()) })
	})
}

func (p *page) pause(paused bool) tea.Cmd {
	return p.call("Saving…", func() (*curatorv1.ChangeResponse, error) {
		return p.service.Pause(p.kit.Env.Ctx, &curatorv1.PauseRequest{Profile: p.profile, Paused: paused})
	})
}

func (p *page) stop() tea.Cmd {
	return p.call("Stopping…", func() (*curatorv1.ChangeResponse, error) {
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
			switch kind := event.GetKind().(type) {
			case *curatorv1.RunEvent_Line:
				out.Line(kind.Line.GetText(), runTone(kind.Line.GetTone()))
			case *curatorv1.RunEvent_Status:
				out.Status(kind.Status)
			case *curatorv1.RunEvent_Done:
				ended = true
				run := kind.Done
				if lines := report(run); len(lines) > 0 {
					out.Line("", tui.TonePlain)
					for _, line := range lines {
						out.Line(line, tui.TonePlain)
					}
				}
				if words := strings.TrimSpace(run.GetWords()); words != "" {
					out.Line("", tui.TonePlain)
					out.Line("What the merge pass said:", tui.ToneDim)
					out.Markdown(words)
				}
				outcome.Note = run.GetSummary()
				if failure := run.GetFailure(); failure != "" {
					outcome.Note, outcome.Problems = strs.Full(failure), true
				}
			}
		})
		if !ended && outcome.Err == nil {
			outcome.Err = errors.New("The server stopped answering before the run ended. The run goes on there, and Runs shows it once it ends.")
		}
		return outcome
	}, func() tea.Cmd { return p.load(nil) })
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

// Lines of what a run did, skill by skill, as the page of the run and the end of its job show them; its summary and its failure are left
// to each to show in its own place
func report(run *curatorv1.Run) []string {
	verb := func(done, would string) string {
		if run.GetPreview() {
			return would
		}
		return done
	}
	var lines []string
	section := func(heading string, names []string) {
		if len(names) == 0 {
			return
		}
		lines = append(lines, heading+": "+strs.And(names)+".")
	}
	section(verb("Marked stale", "To mark stale"), run.GetStale())
	section("Back in use", run.GetRevived())
	section(verb("Archived", "To archive"), run.GetArchived())
	section(verb("Deleted from the archive", "To delete from the archive"), run.GetDeleted())
	var merges []string
	for _, merge := range run.GetMerges() {
		merges = append(merges, merge.GetFrom()+" into "+merge.GetInto())
	}
	section(verb("Merged", "To merge"), merges)
	section(verb("Made", "To make"), run.GetCreated())
	section(verb("Changed", "To change"), run.GetChanged())
	if run.GetUndone() {
		lines = append(lines, "Everything it did was put back.")
	}
	return lines
}

// Run or preview, as the verb of a sentence about it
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
		return "on " + render.Relative(at)
	}
	return render.Relative(at)
}

// The runs of the curator, newest first: enter reads what one did
func (p *page) runs() tea.Cmd {
	t := p.kit.Env.Theme
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Runs",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":runs",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			if len(p.state.GetHistory()) == 0 {
				return []string{"No runs yet. The curator keeps each one here, previews too."}
			}
			lines := []string{"What each run did, newest first. A run can be put back, every change it made undone."}
			if n := int(p.state.GetRuns()); n > 0 {
				lines = append(lines, render.Dim("Ran "+strs.Count(n, "time")+" so far, previews aside.", t))
			}
			if !p.state.GetLogged() {
				lines = append(lines, render.Warm("Changes to skills are not recorded, so runs can't be put back. Turn on History in the options of Skills.", t))
			}
			return lines
		},
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows: func() [][]string {
			var rows [][]string
			for _, run := range p.state.GetHistory() {
				kind := "Run"
				switch {
				case run.GetPreview():
					kind = "Preview"
				case run.GetUndone():
					kind = render.Dim("Put back", t)
				}
				rows = append(rows, []string{render.When(run.GetStarted().AsTime()), kind, run.GetSummary()})
			}
			return rows
		},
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

func (p *page) find(id string) *curatorv1.Run {
	for _, run := range p.state.GetHistory() {
		if run.GetId() == id {
			return run
		}
	}
	return nil
}

// The page of one run: what it did, how long it took, what the merge pass said, and putting it back
func (p *page) runPage(id string) tea.Cmd {
	t := p.kit.Env.Theme
	width, rendered, words := 0, []string(nil), ""
	title := "Run of "
	if p.find(id).GetPreview() {
		title = "Preview of "
	}
	view := cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   title + render.When(p.find(id).GetStarted().AsTime()),
		Key:     Screen + ":run",
		Context: cards.HubContext,
		Lines: func(w int) []string {
			run := p.find(id)
			if run == nil {
				return []string{render.Warm("That run is no longer in the history.", t)}
			}
			lines := append([]string{run.GetSummary()}, report(run)...)
			if started, ended := run.GetStarted(), run.GetEnded(); started != nil && ended != nil {
				lines = append(lines, render.Dim("Took "+strs.Rounded(ended.AsTime().Sub(started.AsTime()))+".", t))
			}
			if failure := run.GetFailure(); failure != "" {
				lines = append(lines, render.Warm(t.Glyphs.Warn+" "+strs.Full(failure), t))
			}
			if snap := run.GetSnapshot(); snap != "" {
				lines = append(lines, render.Dim("The snapshot "+snap+" holds your skills as they were before it, and shows what it changed.", t))
			}
			if text := strings.TrimSpace(run.GetWords()); text != "" {
				if w != width || text != words || rendered == nil {
					width, words = w, text
					rendered = strings.Split(strings.Trim(p.markdown.Render(text, w, t), "\n"), "\n")
				}
				lines = append(append(lines, "", render.Dim("What the merge pass said:", t)), rendered...)
			}
			return lines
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
			return append(hints, wm.Hint{Action: "hub.remove", Label: "put back"})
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
				pg.Confirm(cards.Question{Text: "Put back every change of the run of " + render.When(run.GetStarted().AsTime()) + "? Skills it archived come " +
					"back and merges are undone.", Verb: "Put back"}, func() tea.Cmd {
					return p.call("Putting back…", func() (*curatorv1.ChangeResponse, error) {
						return p.service.Undo(p.kit.Env.Ctx, &curatorv1.UndoRequest{Profile: p.profile, Id: id})
					})
				})
				return nil
			},
		},
	})
	return p.hub.Push(view)
}

// The skills of the profile under the headings of their state: enter opens the page of one
func (p *page) skills() tea.Cmd {
	t := p.kit.Env.Theme
	order := map[string]int{skills.StateActive: 0, skills.StateStale: 1, skills.StateArchived: 2}
	// The skills in the order of the headings of their state and then of their names, what a search reads of each and its detail, made once
	// for each reading of the state and each theme; the rows as last handed to the list, the rows whose cell of use follows the clock, and
	// the second those cells were last made at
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
		Search:  "Search skills",
		Intro: func() []string {
			return []string{"Every skill of the profile. The curator tends the agent's own and those you adopt, never one you pin."}
		},
		Columns: []render.Column{{}, {}, {Flex: 1, Whole: true}},
		Rows: func() [][]string {
			now := time.Now()
			if look := p.kit.Env.Theme.ID(); !made.ok || made.gen != p.gen || made.look != look {
				shown = slices.Clone(p.state.GetSkills())
				slices.SortStableFunc(shown, func(a, b *curatorv1.Skill) int {
					return cmp.Or(cmp.Compare(order[a.GetState()], order[b.GetState()]), cmp.Compare(a.GetName(), b.GetName()))
				})
				rows, words, details, moving = make([][]string, len(shown)), make([]string, len(shown)), make([][]string, len(shown)), nil
				for i, s := range shown {
					rows[i] = []string{s.GetName(), marks(s), usedWords(s)}
					words[i] = s.GetDescription() + " " + s.GetProvenance()
					details[i] = []string{strs.Full(cmp.Or(s.GetDescription(), "No description.")), render.Dim(provenanceWords(s), t)}
					// A use a day ago or more reads as its day, which the clock never changes
					if last := s.GetLastActive(); last != nil && now.Sub(last.AsTime()) < 24*time.Hour {
						moving = append(moving, i)
					}
				}
				made.ok, made.gen, made.look, made.at = true, p.gen, look, now.Unix()
				return rows
			}
			// How long ago a skill was used is said again once a second, the list handed the very rows while none of them reads otherwise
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
		Empty:  func() string { return "No skills yet. The agent writes them as it learns." },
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

// Skill of the name as last read, nil for none
func (p *page) skill(name string) *curatorv1.Skill { return p.named[name] }

// The page of one skill: how it was used and what the curator may do with it, and the acts that change that
func (p *page) skillPage(name string) tea.Cmd {
	t := p.kit.Env.Theme
	var acts []*job
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   name,
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":skill:" + name,
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			s := p.skill(name)
			if s == nil {
				return []string{render.Warm(name+" is no longer there.", t)}
			}
			lines := []string{strs.Full(cmp.Or(s.GetDescription(), "No description."))}
			lines = append(lines, render.Dim(stateTitle(s.GetState())+". "+strs.Capital(activity(s))+". "+provenanceWords(s), t))
			if s.GetPinned() {
				lines = append(lines, "Pinned: the curator leaves it as it is.")
			}
			if s.GetLocked() {
				lines = append(lines, "Locked: the agent can't change it.")
			}
			return lines
		},
		Columns: []render.Column{{}, {Flex: 1, Whole: true}},
		Rows: func() [][]string {
			acts = p.skillActs(name)
			rows := make([][]string, len(acts))
			for i, a := range acts {
				rows[i] = []string{a.title, a.about}
			}
			return rows
		},
		Detail: func(i int) []string { return []string{acts[i].about + "."} },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(acts) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: acts[i].verb}}
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, i int) tea.Cmd { return acts[i].run(l) },
		},
	})
	p.watch(view)
	return p.hub.Push(view)
}

// What can be done with a skill now
func (p *page) skillActs(name string) []*job {
	s := p.skill(name)
	if s == nil {
		return nil
	}
	act := func(title, about, verb string) *job {
		return &job{title: title, about: about, verb: verb, run: func(*cards.List) tea.Cmd { return p.call("Saving…", p.act(name, verb)) }}
	}
	var acts []*job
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
			acts = append(acts, act("Adopt", "Let the curator tend this skill as one of the agent's own", "adopt"))
		}
		if s.GetEligible() && !s.GetPinned() {
			acts = append(acts, &job{title: "Archive", about: "Move the skill to the archive, where it can be restored", verb: "archive",
				run: func(l *cards.List) tea.Cmd {
					text := "Archive " + name + "? You can restore it here."
					if s.GetNeeded() {
						text = "Archive " + name + "? A scheduled job, a bundle or every session loads it and then finds it gone. You can restore it here."
					}
					l.Confirm(cards.Question{Text: text, Verb: "Archive"}, func() tea.Cmd { return p.call("Saving…", p.act(name, "archive")) })
					return nil
				}})
		}
	}
	return append(acts, &job{title: "Changes", about: "Every change to this skill, and taking one back", verb: "open",
		run: func(*cards.List) tea.Cmd { return p.changes(name) }})
}

// The call of the curator an act on the skill makes, by the word that names it: pin, unpin, lock, unlock, adopt, archive or restore; nil
// for any other word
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
		title = "Changes to " + skill
	}
	// More changes than were read may be there
	older := func() bool { return loaded && failure == nil && len(changes) >= limit }
	var view *cards.List
	// Readings asked for, of which only the last is shown, the readings shown, what to run once the last is shown, and whether a reading
	// said it is under way since the last was shown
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
				// Older changes that could not be read are asked for again from the row that reads them, the changes shown kept
				if err != nil && loaded {
					limit = shownLimit
					answers++
					view.Refresh()
					return tea.Batch(append(cmds, p.hub.Fail(tui.Reason(err)))...)
				}
				loaded, failure = true, err
				if err == nil {
					changes, shownLimit = response.GetChanges(), want
				}
				answers++
				view.Refresh()
				return tea.Batch(cmds...)
			}
		})
	}
	// Cells as last made and what they were made of: the readings shown, whether older changes may be read, the theme and the day, which
	// the time of a change of today or of another day is said by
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
		Search:  "Search changes",
		Intro: func() []string {
			return []string{"Who changed what and when, newest first. Taking a change back keeps what was there as a change of its own."}
		},
		Columns: []render.Column{{}, {}, {}, {Flex: 1}},
		Rows: func() [][]string {
			now, more, look := time.Now(), older(), p.kit.Env.Theme.ID()
			if made.ok && made.answers == answers && made.older == more && made.look == look && made.year == now.Year() &&
				made.day == now.YearDay() {
				return made.cells
			}
			rows := make([][]string, len(changes), len(changes)+1)
			for i, c := range changes {
				rows[i] = []string{render.When(c.GetWhen().AsTime()), actorWord(c.GetActor()), actionWords(c.GetAction()), c.GetSkill()}
			}
			if more {
				rows = append(rows, []string{"", "", render.Dim("Older changes", t), ""})
			}
			made.ok, made.answers, made.older, made.look, made.year, made.day, made.cells = true, answers, more, look, now.Year(), now.YearDay(), rows
			return rows
		},
		Detail: func(i int) []string {
			if i >= len(changes) {
				return []string{"The list holds the newest " + strs.Count(limit, "change") + ". Enter reads older ones too."}
			}
			c := changes[i]
			lines := []string{fmt.Sprintf("%s %s %s.", actorWord(c.GetActor()), actionWords(c.GetAction()), c.GetSkill())}
			if into := c.GetInto(); into != "" {
				lines = append(lines, "Merged into "+into+".")
			}
			if n := c.GetBefore(); n > 0 {
				lines = append(lines, render.Dim(strs.Count(int(n), "file")+" before it.", t))
			}
			if n := c.GetAfter(); n > 0 {
				lines = append(lines, render.Dim(strs.Count(int(n), "file")+" after it.", t))
			}
			return lines
		},
		Empty: func() string { return tui.Waiting(loaded, failure, "No changes yet.") },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			switch {
			case i >= 0 && i < len(changes):
				return []wm.Hint{{Action: "hub.use", Label: "take back"}}
			case i == len(changes) && older():
				return []wm.Hint{{Action: "hub.use", Label: "read"}}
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
					return read("Reading older changes…", nil)
				}
				c := changes[i]
				l.Confirm(cards.Question{Text: "Take back “" + actionWords(c.GetAction()) + " " + c.GetSkill() + "” of " + render.When(c.GetWhen().AsTime()) + "?",
					Verb: "Take back"}, func() tea.Cmd {
					p.hub.Busy("Taking back…")
					request := &curatorv1.RevertRequest{Profile: p.profile, Id: c.GetId()}
					return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
						return p.service.Revert(p.kit.Env.Ctx, request)
					}, func(response *curatorv1.ChangeResponse) tea.Cmd {
						// The note of the work in flight stays until the list shows the change taken back
						return tea.Batch(p.load(nil), read("", func() tea.Cmd { return p.hub.Done(response.GetMessage()) }))
					})
				})
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return tea.Batch(p.hub.Push(view), read("Reading the changes…", nil))
}

// Asks how many days, lists what an archive of unused skills or a deletion of archived ones would take, and asks before it acts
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
			p.hub.Busy("Finding skills…")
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
	// The names never change, so their rows are made once and handed back as the very rows
	rows := make([][]string, len(names))
	for i, name := range names {
		rows[i] = []string{name}
	}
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
					text = "Delete " + strs.Count(len(names), "archived skill") + " for good? Nothing brings them back."
				}
				l.Confirm(cards.Question{Text: text, Verb: verb, Deletes: purge}, func() tea.Cmd {
					p.hub.Busy("Working…")
					request := &curatorv1.PruneRequest{Profile: p.profile, Days: int32(days)}
					return tui.Call(p.hub, func() (*curatorv1.PruneResponse, error) { return p.clean(purge, request) },
						func(done *curatorv1.PruneResponse) tea.Cmd {
							// The note of the work in flight stays until the page shows what it did
							return tea.Batch(f.End(), p.load(func() tea.Cmd { return p.hub.Done(done.GetMessage()) }))
						})
				})
				return nil
			},
		},
	})
}

// Pages inside the curator that a search of Settings finds: its lists, and the page of each skill from the last reading of the state, read
// again behind, as reading every skill takes time
func curatorPages(kit *tui.Kit, service curatorv1connect.CuratorServiceClient, name string) []tui.Page {
	pages := []tui.Page{
		{Title: "Skills", About: "Pin, lock, archive or bring back each skill", Words: "pin unpin lock unlock adopt archive restore", Argument: "skills"},
		{Title: "Runs", About: "What each run of the curator did, and putting one back", Words: "history undo", Argument: "runs"},
		{Title: "Changes", About: "Every change to your skills, and taking one back", Words: "ledger undo", Argument: "changes"},
		{Title: "Snapshots", About: "Copies of your skills taken before runs, and putting them back", Words: "backup rollback restore",
			Argument: snapshotsArg},
	}
	return append(pages, tui.Remembered("curator:"+name, func() []tui.Page { return skillPages(kit, service, name) })...)
}

// Pages of the skills as they are now, nil when the state can't be read
func skillPages(kit *tui.Kit, service curatorv1connect.CuratorServiceClient, name string) []tui.Page {
	state, err := service.State(kit.Env.Ctx, &curatorv1.StateRequest{Profile: name})
	if err != nil {
		return nil
	}
	pages := []tui.Page{}
	for _, s := range state.GetSkills() {
		pages = append(pages, tui.Page{Title: s.GetName(), Trail: []string{"Skills"}, About: "A skill", Words: s.GetDescription(),
			Argument: "skill " + s.GetName()})
	}
	return pages
}

// Marks of a skill: pinned and locked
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

// How a skill was used, in words, as its row shows it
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

// How a skill was used, viewed and changed, in words, as its page shows it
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
	from := cmp.Or(provenances[s.GetProvenance()], "One of your own")
	switch {
	case s.GetNeeded():
		return from + ". A scheduled job, a bundle or every session loads it, so the curator leaves it as it is."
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

// Who made a change to the skills, as the start of a sentence
func actorWord(actor string) string {
	if actor == skills.ActorUser {
		return "You"
	}
	return strs.Capital(actor)
}

// What a change to the skills did, as the verb after who made it
func actionWords(action string) string {
	wording, _ := skills.Worded(action)
	return wording.Did
}
