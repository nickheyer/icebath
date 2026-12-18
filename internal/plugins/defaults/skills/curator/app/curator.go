package app

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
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

// drawable sanitizes text from skills, curator runs, merge output, the change log, or snapshots for terminal rendering.
// term.SanitizeDisplay strips ANSI escapes and control characters; term.StripToolMetadata strips bidi controls and Unicode tag runes.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain collapses sanitized text onto a single line for table cells and titles.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// plainAll applies plain to each element in texts.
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

// changesPage sets the page size for the skill change log.
const changesPage = 200

// page manages curator UI state and subviews for a single profile.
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
	// gen increments on each applied state snapshot to key cached view rows; named indexes skills by name.
	gen   int
	named map[string]*curatorv1.Skill
	// asked tracks in-flight state loads so only the latest response updates UI state and runs queued callbacks.
	asked int
	thens []func() tea.Cmd
}

// row represents a top-level item on the curator root view: action job, config setting, or advanced settings link.
type row struct {
	group    string
	job      *job
	setting  *configv1.Setting
	advanced bool
}

// job describes a selectable curator action row.
type job struct {
	title, value, about, verb string
	run                       func(l *cards.List) tea.Cmd
	// lines holds optional static detail lines displayed above about, and detail computes them lazily.
	lines  []string
	detail func() []string
}

func (j *job) details() []string {
	lines := j.lines
	if j.detail != nil {
		lines = j.detail()
	}
	return append(append([]string(nil), lines...), j.about+".")
}

func (p *page) open(target string) tea.Cmd {
	t := p.kit.Env.Theme
	p.markdown = render.NewMarkdown()
	var shown []row
	// Cached rows and cell slices keyed by state generation and theme ID to preserve list layout measurements.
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
			cur := p.kit.Env.Theme
			rows := p.rows()
			cells := make([][]string, len(rows))
			for i, r := range rows {
				switch {
				case r.job != nil:
					cells[i] = []string{r.job.title, render.Dim(r.job.value, cur), r.job.about}
				case r.setting != nil:
					cells[i] = p.options.Cells(r.setting)
				default:
					cells[i], _, _ = p.options.OwnAdvanced(curatorconfig.Key)
				}
			}
			if look := cur.ID(); !made.ok || made.gen != p.gen || made.look != look || !slices.EqualFunc(cells, made.cells, same) {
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
				return r.job.details()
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
	p.hub.Busy("Loading curator...")
	// Load state and config options concurrently; navigate to target once both settle and state succeeded.
	both := 2
	reach := func() tea.Cmd {
		if both--; both > 0 || p.err != nil {
			return nil
		}
		return p.reach(target)
	}
	return tea.Batch(cmd, p.load(reach), p.options.Load(reach))
}

// refresh reloads curator state and config options, showing a busy indicator until state returns.
func (p *page) refresh() tea.Cmd {
	p.hub.Busy("Refreshing curator...")
	return tea.Batch(p.load(func() tea.Cmd {
		if p.hub.Waiting() {
			p.hub.Quiet()
		}
		return nil
	}), p.options.Load(nil))
}

// status formats the status-bar summary showing whether the curator is active, disabled, paused, or scheduled.
func (p *page) status() string {
	if p.state == nil {
		return ""
	}
	next := p.state.GetNextRun()
	switch {
	case p.state.GetRunning():
		return "Running now"
	case !p.state.GetEnabled():
		return "Off, manual runs only"
	case p.state.GetPaused():
		return "Paused, manual runs only"
	case next != nil && next.AsTime().After(time.Now()):
		return "Next run " + when(next.AsTime()) + ", when idle"
	}
	return "Runs when idle"
}

// latest returns summary detail lines for the Runs row, or nil if no runs exist.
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
		jobs = append(jobs, &job{title: "Stop", about: "Stop the current run and keep its changes so far", verb: "stop",
			run: func(*cards.List) tea.Cmd { return p.stop() }})
	} else {
		jobs = append(jobs, &job{title: "Run", about: "Curate skills now", verb: "run", run: func(l *cards.List) tea.Cmd {
			text := "Run curator now?"
			if p.state.GetConsolidate() {
				text = "Run curator now? A model will merge overlapping skills, which takes longer and uses tokens."
			}
			l.Confirm(cards.Question{Text: text, Verb: "Run"}, func() tea.Cmd { return p.run(false) })
			return nil
		}}, &job{title: "Preview", about: "Preview planned changes without modifying skills", verb: "preview",
			run: func(*cards.List) tea.Cmd { return p.run(true) }})
	}
	if p.state.GetPaused() {
		jobs = append(jobs, &job{title: "Resume", about: "Resume scheduled curator runs", verb: "resume",
			run: func(*cards.List) tea.Cmd { return p.pause(false) }})
	} else {
		jobs = append(jobs, &job{title: "Pause", about: "Pause scheduled curator runs until resumed", verb: "pause",
			run: func(*cards.List) tea.Cmd { return p.pause(true) }})
	}
	return append(jobs, &job{title: "Skills", value: strconv.Itoa(len(p.state.GetSkills())), about: "Pin, lock, archive, or restore skills",
		verb: "open", run: func(*cards.List) tea.Cmd { return p.skills() }})
}

func (p *page) historyJobs() []*job {
	return []*job{
		{title: "Runs", value: strconv.Itoa(len(p.state.GetHistory())), about: "Review or undo curator runs", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.runs() }, lines: p.latest()},
		{title: "Changes", about: "Review or revert skill changes", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.changes("") }},
		{title: "Snapshots", about: "Restore skill snapshots created before runs", verb: "open",
			run: func(*cards.List) tea.Cmd { return p.snapshots() }},
	}
}

func (p *page) cleanJobs() []*job {
	return []*job{
		{title: "Archive", about: "Archive unused skills", verb: "choose",
			run: func(*cards.List) tea.Cmd { return p.prune(false) }},
		{title: "Delete", about: "Permanently delete old archived skills", verb: "choose",
			run: func(*cards.List) tea.Cmd { return p.prune(true) }},
	}
}

// reach navigates to the initial subview or skill action specified by target, or filters the root view otherwise.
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
		// Settings search routes directly to a skill via "skill <name>".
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

// load fetches curator state, refreshes all open views, and runs queued callbacks.
// Only the latest in-flight request updates state; options reload separately on open and refresh.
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
			// Dismiss the initial load spinner once data arrives while preserving newer notices.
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

// call executes a mutation RPC with a busy status, reloads state, and displays the resulting message.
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

// run executes a curator run or preview in a job page; closing the page lets the server run finish.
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
			// Refresh underlying state as soon as the stream starts so Stop replaces Run immediately.
			if !begun {
				begun = true
				p.kit.Apply(func() tea.Cmd { return p.load(nil) })
			}
			if runEvent(out, event, outcome) {
				ended = true
			}
		})
		if !ended && outcome.Err == nil {
			outcome.Err = errors.New("Lost connection before the run finished. The run continues in the background and will appear in Runs when complete.")
		}
		return outcome
	}, func() tea.Cmd { return p.load(nil) })
}

// runEvent applies one streamed run event to the job page and outcome, returning true when the run ends.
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

// runTone converts a proto Tone enum to a tui.Tone for job page lines.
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

// undone is shown on reverted runs; mergeSaid heads merge-pass model output.
const undone, mergeSaid = "All changes from this run were reverted.", "Merge pass output"

// report formats a run's skill changes as sanitized label/value facts.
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

// kindOf returns the past-tense verb prefix ("Ran" or "Previewed") for a run summary.
func kindOf(run *curatorv1.Run) string {
	if run.GetPreview() {
		return "Previewed"
	}
	return "Ran"
}

// when formats a timestamp as a concise relative phrase suitable after a verb.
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

// runs opens the curator run history list page (newest first).
func (p *page) runs() tea.Cmd {
	t := p.kit.Env.Theme
	view := cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Runs",
		Glyph:   t.Glyphs.Findings,
		Key:     Screen + ":runs",
		Context: cards.HubContext,
		Primary: "hub.use",
		// Exclude previews from the completed-run count shown in the status bar.
		Status: func() string {
			if n := int(p.state.GetRuns()); n > 0 {
				return strs.Count(n, "run") + " so far"
			}
			return ""
		},
		Empty:   func() string { return "No runs yet." },
		Columns: []render.Column{{}, {}, {Flex: 1}},
		Rows:    func() [][]string { return runRows(p.state.GetHistory(), p.kit.Env.Theme) },
		Hints: func(_ *cards.List, i int) []wm.Hint {
			if i < 0 || i >= len(p.state.GetHistory()) {
				return []wm.Hint{}
			}
			return []wm.Hint{{Action: "hub.use", Label: "open"}}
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

// runRows formats sanitized table rows (timestamp, kind, summary) for each run in history.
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

// runPage opens the detail page for a single run.
func (p *page) runPage(id string) tea.Cmd {
	return p.hub.Push(p.runView(id))
}

// runView builds the detail page for run id, sanitizing summary, failure, snapshot ID, and merge output.
func (p *page) runView(id string) *cards.Page {
	width, rendered, words := 0, []string(nil), ""
	var look theme.ID
	title := "Run, "
	if p.find(id).GetPreview() {
		title = "Preview, "
	}
	return cards.NewPage(p.kit.Env, cards.PageSpec{
		Title:   title + strs.When(p.find(id).GetStarted().AsTime()),
		Key:     Screen + ":run",
		Context: cards.HubContext,
		Lines: func(w int) []string {
			t := p.kit.Env.Theme
			run := p.find(id)
			if run == nil {
				return []string{render.Warm("Run not found in history.", t)}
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
				notes = append(notes, render.Dim("Snapshot "+plain(snap)+" captured skills before this run and shows what changed.", t))
			}
			var said []string
			if text := strings.TrimSpace(drawable(run.GetWords())); text != "" {
				if w != width || text != words || look != t.ID() || rendered == nil {
					width, words, look = w, text, t.ID()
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
				pg.Confirm(cards.Question{Text: "Revert all changes from run " + strs.On(run.GetStarted().AsTime()) + "? Archived skills will be " +
					"restored and merges undone.", Verb: "Restore"}, func() tea.Cmd {
					return p.call("Reverting...", func() (*curatorv1.ChangeResponse, error) {
						return p.service.Undo(p.kit.Env.Ctx, &curatorv1.UndoRequest{Profile: p.profile, Id: id})
					})
				})
				return nil
			},
		},
	})
}

// skills opens the profile skills list grouped by lifecycle state.
func (p *page) skills() tea.Cmd {
	t := p.kit.Env.Theme
	order := map[string]int{skills.StateActive: 0, skills.StateStale: 1, skills.StateArchived: 2}
	// Cache sorted skills, search keywords, details, and rows per state generation and theme, tracking rows with recent relative times.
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
			now, cur := time.Now(), p.kit.Env.Theme
			if look := cur.ID(); !made.ok || made.gen != p.gen || made.look != look {
				shown = slices.Clone(p.state.GetSkills())
				slices.SortStableFunc(shown, func(a, b *curatorv1.Skill) int {
					return cmp.Or(cmp.Compare(order[a.GetState()], order[b.GetState()]), cmp.Compare(a.GetName(), b.GetName()))
				})
				rows, words, details, moving = make([][]string, len(shown)), make([]string, len(shown)), make([][]string, len(shown)), nil
				for i, s := range shown {
					rows[i], details[i] = skillRow(s, cur)
					words[i] = s.GetDescription() + " " + s.GetProvenance()
					// Timestamps older than 24h display fixed dates and do not need per-second refreshes.
					if last := s.GetLastActive(); last != nil && now.Sub(last.AsTime()) < 24*time.Hour {
						moving = append(moving, i)
					}
				}
				made.ok, made.gen, made.look, made.at = true, p.gen, look, now.Unix()
				return rows
			}
			// Reformat recent relative timestamps at most once per second, cloning rows only when text changes.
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

// skillRow formats sanitized table cells and detail lines for a skill row.
func skillRow(s *curatorv1.Skill, t theme.Theme) ([]string, []string) {
	detail := []string{render.Dim(provenanceWords(s), t)}
	if about := strs.Full(drawable(s.GetDescription())); about != "" {
		detail = []string{about, render.Dim(provenanceWords(s), t)}
	}
	return []string{plain(s.GetName()), marks(s), usedWords(s)}, detail
}

// skill returns the named skill from the latest state snapshot, or nil.
func (p *page) skill(name string) *curatorv1.Skill { return p.named[name] }

// skillPage opens the detail view for a single skill.
func (p *page) skillPage(name string) tea.Cmd {
	view := p.skillView(name)
	p.watch(view)
	return p.hub.Push(view)
}

// skillView builds the list view for a single skill with a sanitized title.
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
			cur := p.kit.Env.Theme
			acts = p.skillActs(name)
			rows := make([][]string, len(acts))
			for i, a := range acts {
				rows[i] = []string{a.title, a.about}
				if a.run == nil {
					rows[i][1] = render.Dim(a.about, cur)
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

// skillActs returns the rows for a skill's detail view: an About summary row followed by available actions.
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
		lines = append(lines, "Pinned: excluded from curator changes.")
	}
	if s.GetLocked() {
		lines = append(lines, "Locked: excluded from agent edits.")
		// Displays the active OS lock-enforcement mechanism and its limitations alongside the lock badge.
		if hold := p.state.GetLockHold(); hold.GetText() != "" {
			held := append([]string{hold.GetText()}, hold.GetLimits()...)
			if why := hold.GetWhy(); why != "" {
				held = append(held, why)
			}
			lines = append(lines, render.Dim(drawable(strings.Join(held, " ")), p.kit.Env.Theme))
		}
	}
	state := stateTitle(s.GetState())
	if marked := marks(s); marked != "" {
		state += ", " + marked
	}
	acts := []*job{{title: "About", about: state, lines: lines}}
	if s.GetState() == skills.StateArchived {
		acts = append(acts, act("Restore", "Restore skill from the archive", "restore"))
	} else {
		if s.GetEligible() {
			if s.GetPinned() {
				acts = append(acts, act("Unpin", "Allow curator to manage this skill again", "unpin"))
			} else {
				acts = append(acts, act("Pin", "Prevent curator from archiving or merging this skill", "pin"))
			}
		}
		if s.GetLocked() {
			acts = append(acts, act("Unlock", "Allow agent edits to this skill again", "unlock"))
		} else {
			acts = append(acts, act("Lock", "Prevent agent from modifying this skill", "lock"))
		}
		if s.GetEligible() && !s.GetTended() {
			acts = append(acts, act("Adopt", "Allow curator to manage this skill alongside agent-written skills", "adopt"))
		}
		if s.GetEligible() && !s.GetPinned() {
			acts = append(acts, &job{title: "Archive", about: "Move skill to the archive where it can be restored", verb: "archive",
				run: func(l *cards.List) tea.Cmd {
					l.Confirm(archiving(s), func() tea.Cmd { return p.call("Saving...", p.act(name, "archive")) })
					return nil
				}})
		}
	}
	return append(acts, &job{title: "Changes", about: "Review or revert changes to this skill", verb: "open",
		run: func(*cards.List) tea.Cmd { return p.changes(name) }})
}

// archiving builds the confirmation prompt shown before archiving a skill.
func archiving(s *curatorv1.Skill) cards.Question {
	text := "Archive " + plain(s.GetName()) + "? You can restore it later."
	if s.GetNeeded() {
		text = "Archive " + plain(s.GetName()) + "? A scheduled job, bundle, or always-loaded config requires it and will miss it. You can restore it later."
	}
	return cards.Question{Text: text, Verb: "Archive"}
}

// act returns the RPC caller for a skill action verb, or nil for unknown verbs.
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

// changes opens the change log page (all skills or a single skill) with pagination and per-entry revert.
func (p *page) changes(skill string) tea.Cmd {
	t := p.kit.Env.Theme
	var changes []*curatorv1.Change
	// Current page size limit and last applied limit.
	loaded, limit, shownLimit := false, changesPage, changesPage
	var failure error
	title := "Changes"
	if skill != "" {
		title = "Changes for " + plain(skill)
	}
	// Show the load-more row when the response hit the requested limit.
	older := func() bool { return loaded && failure == nil && len(changes) >= limit }
	var view *cards.List
	// Track in-flight paginated reads so stale responses do not overwrite newer results.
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
				// Preserve existing rows if pagination fails so the user can retry "Older changes".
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
	// Cached cell slices invalidated when answers, older flag, theme, or calendar day changes (for relative timestamps).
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
				return []string{"Showing the newest " + strs.Count(limit, "change") + ". Load older entries."}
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
				return []wm.Hint{{Action: "hub.use", Label: "load older"}}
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
					return read("Loading older changes...", nil)
				}
				c := changes[i]
				l.Confirm(takingBack(c), func() tea.Cmd {
					p.hub.Busy("Reverting...")
					request := &curatorv1.RevertRequest{Profile: p.profile, Id: c.GetId()}
					return tui.Call(p.hub, func() (*curatorv1.ChangeResponse, error) {
						return p.service.Revert(p.kit.Env.Ctx, request)
					}, func(response *curatorv1.ChangeResponse) tea.Cmd {
						// Clear the busy spinner only after the reloaded list reflects the revert.
						return tea.Batch(p.load(nil), read("", func() tea.Cmd { return p.hub.Done(response.GetMessage()) }))
					})
				})
				return nil
			},
		},
	})
	view.ToggleDetail()
	p.watch(view)
	return tea.Batch(p.hub.Push(view), read("Loading changes...", nil))
}

// changeRow returns sanitized table cells for a change entry.
func changeRow(c *curatorv1.Change) []string {
	return []string{strs.When(c.GetWhen().AsTime()), actorWord(c.GetActor()), actionWords(c.GetAction()), plain(c.GetSkill())}
}

// changeDetail formats a change entry as a single sentence.
func changeDetail(c *curatorv1.Change) string {
	return fmt.Sprintf("%s %s %s.", actorWord(c.GetActor()), actionWords(c.GetAction()), plain(c.GetSkill()))
}

// changeFacts returns labeled facts for merge target and pre/post file counts.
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

// takingBack builds the confirmation prompt for reverting a single change entry.
func takingBack(c *curatorv1.Change) cards.Question {
	return cards.Question{Text: "Revert \"" + actionWords(c.GetAction()) + " " + plain(c.GetSkill()) + "\" from " + strs.When(c.GetWhen().AsTime()) + "?",
		Verb: "Undo"}
}

// prune prompts for a day threshold, searches matching skills, and displays confirmation results before archiving or purging.
func (p *page) prune(purge bool) tea.Cmd {
	title, verb, days := "Archive", "Archive", p.state.GetArchiveAfter()
	help := "Skills unused for at least this many days (for example 30)."
	if purge {
		title, verb, days = "Delete", "Delete", p.state.GetArchiveTtl()
		help = "Skills archived at least this many days ago (for example 90)."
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
				return p.hub.Fail("Enter a number of days, such as 30.")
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

// matches lists skills selected for archiving or deletion with confirmation before modifying them.
func (p *page) matches(f *tui.Flow, purge bool, verb string, days int, names []string) wm.Card {
	logged := p.state.GetLogged()
	// Skill names are static here, so build the table rows once.
	rows := pruned(names)
	return cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   strs.Count(len(names), "skill"),
		Key:     Screen + ":clean",
		Context: cards.HubContext,
		Primary: "hub.use",
		Intro: func() []string {
			switch {
			case !purge:
				return []string{"These skills will move to the archive, where each can be restored."}
			case logged:
				return []string{"These skills will leave the archive permanently. Change history can still restore them."}
			}
			return []string{"These skills will leave the archive permanently. Change history is disabled, so they cannot be recovered."}
		},
		Columns: []render.Column{{Flex: 1}},
		Rows:    func() [][]string { return rows },
		Hints:   func(*cards.List, int) []wm.Hint { return []wm.Hint{{Action: "hub.use", Label: strings.ToLower(verb)}} },
		Free:    map[string]bool{"hub.use": true},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(l *cards.List, _ int) tea.Cmd {
				text := "Archive " + strs.Count(len(names), "skill") + "? You can restore them later."
				switch {
				case purge && logged:
					text = "Delete " + strs.Count(len(names), "archived skill") + " permanently? Change history can still restore them."
				case purge:
					text = "Delete " + strs.Count(len(names), "archived skill") + " permanently? They cannot be recovered."
				}
				l.Confirm(cards.Question{Text: text, Verb: verb, Deletes: purge}, func() tea.Cmd {
					p.hub.Busy("Working...")
					request := &curatorv1.PruneRequest{Profile: p.profile, Days: int32(days)}
					return tui.Call(p.hub, func() (*curatorv1.PruneResponse, error) { return p.clean(purge, request) },
						func(done *curatorv1.PruneResponse) tea.Cmd {
							// Keep the busy banner until the refreshed state reflects the cleanup.
							return tea.Batch(f.End(), p.load(func() tea.Cmd { return p.hub.Done(done.GetMessage()) }))
						})
				})
				return nil
			},
		},
	})
}

// pruned builds single-column sanitized rows for matched skill names.
func pruned(names []string) [][]string {
	rows := make([][]string, len(names))
	for i, name := range names {
		rows[i] = []string{plain(name)}
	}
	return rows
}

// curatorPages returns searchable curator pages plus lazily cached per-skill pages.
func curatorPages(kit *tui.Kit, service curatorv1connect.CuratorServiceClient, name string) []tui.Page {
	pages := []tui.Page{
		{Title: "Skills", About: "Pin, lock, archive, or restore skills", Words: "pin unpin lock unlock adopt archive restore", Argument: "skills"},
		{Title: "Runs", About: "Review or undo curator runs", Words: "history undo", Argument: "runs"},
		{Title: "Changes", About: "Review or revert skill changes", Words: "ledger undo", Argument: "changes"},
		{Title: "Snapshots", About: "Restore skill snapshots created before runs", Words: "backup rollback restore",
			Argument: snapshotsArg},
	}
	return append(pages, kit.Remembered("curator:"+name, func() []tui.Page { return skillPages(kit, service, name) })...)
}

// skillPages loads curator state and builds search pages for each skill, or nil on error.
func skillPages(kit *tui.Kit, service curatorv1connect.CuratorServiceClient, name string) []tui.Page {
	state, err := service.State(kit.Env.Ctx, &curatorv1.StateRequest{Profile: name})
	if err != nil {
		return nil
	}
	return statePages(state)
}

// statePages returns searchable page entries for all skills in state.
func statePages(state *curatorv1.StateResponse) []tui.Page {
	pages := []tui.Page{}
	for _, s := range state.GetSkills() {
		pages = append(pages, tui.Page{Title: plain(s.GetName()), Trail: []string{"Skills"}, About: "A skill", Words: s.GetDescription(),
			Argument: "skill " + s.GetName()})
	}
	return pages
}

// marks joins active Pinned and Locked badges for a skill.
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

// usedWords formats usage count and relative last-active timestamp for table rows.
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

// activity formats usage, view, and edit counts plus last-active timestamp for a skill detail page.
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

// Human-readable provenance descriptions mapped by skill origin, built on first use.
var provenances = sync.OnceValue(func() map[string]string {
	return map[string]string{"agent": "Written by the agent", "learn": "Created with /learn", "bundled": "Bundled with icebath",
		"hub": "Installed from skill hub", "external": "From an extra skills folder"}
})

// provenanceWords formats the origin and curator management status of a skill.
func provenanceWords(s *curatorv1.Skill) string {
	from := cmp.Or(provenances()[s.GetProvenance()], "Custom")
	switch {
	case s.GetNeeded():
		return from + ". Required by a scheduled job, bundle, or always-loaded config, so the curator never modifies it."
	case s.GetTended():
		return from + ". Managed by the curator."
	case s.GetEligible() && s.GetState() != skills.StateArchived:
		return from + ". Ignored by the curator unless you adopt it."
	}
	return from + ". Ignored by the curator."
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

// actorWord formats a change actor for sentence-initial display.
func actorWord(actor string) string {
	if actor == skills.ActorUser {
		return "You"
	}
	return strs.Capital(plain(actor))
}

// actionWords returns the sanitized past-tense verb for a skill ledger action.
func actionWords(action string) string {
	wording, _ := skills.Worded(action)
	return plain(wording.Did)
}
