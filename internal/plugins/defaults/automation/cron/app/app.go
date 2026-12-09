package app

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/app/known"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/runner"
	runnerapp "github.com/nickheyer/icebath/v2/internal/runner/app"
	runnerconfig "github.com/nickheyer/icebath/v2/internal/runner/config"
	toolsapp "github.com/nickheyer/icebath/v2/internal/tools/app"
	cronv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/cron/v1/cronv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/skills/v1/skillsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/runner/v1/runnerv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the jobs screen ID
const Screen = "cron"

// jobsContext is the keymap context for the jobs list, and attemptContext is the keymap context for the page with one ledger attempt
const (
	jobsContext    = "cron"
	attemptContext = "cron.attempt"
)

var jobKeys = []keys.Action{
	{ID: "cron.blueprints", Context: jobsContext, Label: "blueprints", Doc: "Schedule a job from a blueprint", Default: []string{"b"}},
	{ID: "cron.run", Context: jobsContext, Label: "run", Doc: "Run the selected job now", Default: []string{"r"}},
	{ID: "cron.pause", Context: jobsContext, Label: "pause", Doc: "Pause or resume the selected job", Default: []string{"p"}},
	{ID: "cron.session", Context: attemptContext, Label: "session", Doc: "List every attempt in this attempt's session", Default: []string{"s"}},
}

// Arguments that open the new job form or the blueprints over the list
const (
	argNew        = "new"
	argBlueprints = "blueprints"
)

type screens struct{}

func Register(registry *app.Registry, views *toolsapp.Registry) {
	registry.Register(screens{})
	views.Register(results{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service, runners := cronv1connect.NewCronServiceClient(conn), runnerv1connect.NewRunnerServiceClient(conn)
	skills, tools := skillsv1connect.NewSkillsServiceClient(conn), toolsv1connect.NewToolServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   55,
		Title:   "Jobs",
		Short:   "Manage scheduled prompts and templates",
		Slash:   []string{"cron"},
		Aliases: []string{"jobs"},
		Usage:   "[@profile] [new|blueprints]",
		Actions: jobKeys,
		Where:   map[string]string{jobsContext: "jobs", attemptContext: "a job attempt"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&jobs{kit: kit, service: service, runners: runners, skills: skills, tools: tools, profile: name,
				markdown: render.NewMarkdown()}).open(rest)
		},
	}}
}

// One profile's jobs, with the suggestions waiting above them
type jobs struct {
	kit     *tui.Kit
	service cronv1connect.CronServiceClient
	runners runnerv1connect.RunnerServiceClient
	// skills and tools read what a job's lists pick from
	skills skillsv1connect.SkillsServiceClient
	tools  toolsv1connect.ToolServiceClient
	// Name of the profile to read jobs from, or empty to use the active profile
	profile     string
	markdown    *render.Markdown
	hub         *cards.Hub
	list        *cards.List
	jobs        []*cronv1.Job
	suggestions []*cronv1.Suggestion
	loaded      bool
	err         error
	// Count of the reads asked, and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Count of the times the jobs read changed, and the list rows last made from them
	gen   int
	table table
	// The note along the bottom says the jobs are being read, which it stops saying once they are
	reading bool
	// Count of schedule previews asked, so the answer to one asked before another, or before the form was sent or closed, is dropped.
	// And whether the note along the bottom says one is being read
	previewed  int
	previewing bool
	// Places the jobs deliver to, which say their addresses in words, read with the first list
	places runnerapp.Places
	// scheduler is the outside scheduler that decides when the jobs run. It is empty when icebath's built-in clock runs them.
	scheduler string
}

// The list rows as last made, with the generation and the look they were made from. Rows that tell how long ago something was are made
// again once a second. When rows made again read the same as the rows before, the rows before are given back, so the list finds nothing
// changed, until the minute turns, when the new rows are given back so the lines under the list that tell the time are asked for again
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// The rows, made by build only once the generation or the look changed since they were last made or, for rows that follow the clock, a
// second went by
func (t *table) of(gen int, look theme.ID, clocked bool, build func() [][]string) [][]string {
	now := time.Now()
	same := t.ok && t.gen == gen && t.look == look
	if same && (!clocked || now.Sub(t.at) < time.Second) {
		return t.rows
	}
	rows := build()
	if same && now.Truncate(time.Minute).Equal(t.at.Truncate(time.Minute)) &&
		slices.EqualFunc(rows, t.rows, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.at = now
		return t.rows
	}
	t.ok, t.gen, t.look, t.at, t.rows = true, gen, look, now, rows
	return rows
}

// row returns the suggestion or the job at list row i: suggestions waiting first, then the jobs
func (j *jobs) row(i int) (*cronv1.Suggestion, *cronv1.Job) {
	if i >= 0 && i < len(j.suggestions) {
		return j.suggestions[i], nil
	}
	if i -= len(j.suggestions); i >= 0 && i < len(j.jobs) {
		return nil, j.jobs[i]
	}
	return nil, nil
}

func (j *jobs) open(argument string) tea.Cmd {
	t := j.kit.Env.Theme
	j.list = cards.NewList(j.kit.Env, cards.ListSpec{
		Title:   "Jobs",
		Glyph:   t.Glyphs.Jobs,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{jobsContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		// The rows are made again only once the jobs or the look changed, and once a second for when each runs next. While they read the
		// same, the rows made before are given back
		Rows: func() [][]string {
			return j.table.of(j.gen, j.kit.Env.Theme.ID(), true, j.rows)
		},
		Group: func(i int) string {
			g, job := j.row(i)
			switch {
			case g != nil:
				return "Suggested"
			case job == nil:
				return ""
			case job.GetState() == "paused":
				return "Paused"
			case job.GetState() == "completed":
				return "Done"
			}
			return "Scheduled"
		},
		Detail: func(i int) []string { return j.detail(i) },
		Facts:  func(i int) []render.Fact { return j.facts(i) },
		Empty: func() string {
			if !j.loaded {
				// The hub's foot shows the first read's spinner.
				return ""
			}
			return tui.Waiting(j.loaded, j.err, "No jobs yet.")
		},
		// The frame's trailer shows the outside scheduler that decides when the jobs run, and is empty when icebath's built-in clock
		// runs them.
		Status: j.status,
		Free:   map[string]bool{"hub.add": true, "cron.blueprints": true, "hub.refresh": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			add, blueprints := wm.Hint{Action: "hub.add", Label: "add"}, wm.Hint{Action: "cron.blueprints"}
			g, job := j.row(i)
			switch {
			case g != nil:
				return []wm.Hint{{Action: "hub.use", Label: "choose"}, add, blueprints}
			case job == nil:
				return []wm.Hint{add, blueprints}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "open"}, {Action: "cron.run"}}
			// A job that made all its runs is not paused or resumed, only scheduled again by changing its schedule
			switch job.GetState() {
			case "scheduled":
				hints = append(hints, wm.Hint{Action: "cron.pause", Label: "pause"})
			case "paused":
				hints = append(hints, wm.Hint{Action: "cron.pause", Label: "resume"})
			}
			return append(hints, wm.Hint{Action: "hub.edit", Label: "edit"}, wm.Hint{Action: "hub.remove", Label: "remove"}, add)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				g, job := j.row(i)
				switch {
				case g != nil:
					return j.suggestion(g)
				case job != nil:
					return j.menu(job)
				}
				return nil
			},
			"hub.add":         func(*cards.List, int) tea.Cmd { return j.edit(nil) },
			"cron.blueprints": func(*cards.List, int) tea.Cmd { return j.blueprints() },
			"hub.edit": func(_ *cards.List, i int) tea.Cmd {
				if _, job := j.row(i); job != nil {
					return j.edit(job)
				}
				return nil
			},
			"cron.run": func(_ *cards.List, i int) tea.Cmd {
				if _, job := j.row(i); job != nil {
					return j.run(job, "")
				}
				return nil
			},
			"cron.pause": func(_ *cards.List, i int) tea.Cmd {
				if _, job := j.row(i); job != nil && job.GetState() != "completed" {
					return j.toggle(job)
				}
				return nil
			},
			"hub.remove": func(_ *cards.List, i int) tea.Cmd {
				if _, job := j.row(i); job != nil {
					return j.remove(job)
				}
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				j.hub.Busy("Reading the jobs...")
				j.reading = true
				return j.load(nil)
			},
		},
	})
	j.list.ToggleDetail()
	hub, cmd := j.kit.Show(Screen, j.list)
	j.hub = hub
	j.hub.Busy("Reading the jobs...")
	j.reading = true
	var then func() tea.Cmd
	switch argument {
	case argNew:
		then = func() tea.Cmd { return j.edit(nil) }
	case argBlueprints:
		then = j.blueprints
	}
	return tea.Batch(cmd, j.load(then))
}

// timeOf returns the stamp as a time, or the zero time when the stamp is nil
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// drawable returns text from the jobs store, the runner's ledger, a job's run, a plugin's blueprint or the agent's suggestion that is safe
// to draw with its line breaks kept. term.SanitizeDisplay removes the escape sequences and control characters that could restyle the screen
// or hide a line behind a carriage return, and term.StripToolMetadata removes the bidi controls that would turn the text around and the TAG
// characters a terminal never shows.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain returns such text as one line that is safe to draw, as drawable makes it, with every run of spaces and line breaks as one space.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// rows returns the list rows: the suggestions waiting, then the jobs
func (j *jobs) rows() [][]string {
	t := j.kit.Env.Theme
	rows := make([][]string, 0, len(j.suggestions)+len(j.jobs))
	for _, g := range j.suggestions {
		rows = append(rows, []string{plain(g.GetTitle()), render.Dim(plain(g.GetSchedule()), t), render.Dim("Suggested", t)})
	}
	for _, job := range j.jobs {
		rows = append(rows, j.cells(job))
	}
	return rows
}

// status returns the frame's trailer: the outside scheduler that decides when the jobs run, and empty text when icebath's built-in clock
// runs them
func (j *jobs) status() string {
	if j.scheduler == "" {
		return ""
	}
	return "Run by " + plain(j.scheduler)
}

// cells returns the cells for a job's row: its title, its schedule and its current state
func (j *jobs) cells(job *cronv1.Job) []string {
	t := j.kit.Env.Theme
	next := strs.Relative(timeOf(job.GetNextRun()))
	state := ""
	switch {
	case job.GetRunning():
		state = render.Cool("Running now", t)
	case job.GetState() == "paused" && job.GetResumeAt() != nil:
		state = render.Dim("Paused until "+clock(job.GetResumeAt()), t)
	case job.GetState() == "paused":
		state = render.Dim("Paused", t)
	case job.GetState() == "completed":
		state = render.Dim("Done", t)
	case job.GetHeldUntil() != nil:
		state = render.Warm("Held until "+clock(job.GetHeldUntil()), t)
	case job.GetRetryAt() != nil:
		state = render.Warm(fmt.Sprintf("Retry %d of %d, %s", job.GetRetryAttempt(), job.GetRetries(), strs.Relative(timeOf(job.GetRetryAt()))), t)
	case job.GetLastStatus() == "error" && next != "":
		state = render.Warm("Failed last time, next "+next, t)
	case job.GetLastStatus() == "error":
		state = render.Warm("Failed last time", t)
	case next != "":
		state = "Next " + next
	}
	return []string{plain(job.GetTitle()), render.Dim(plain(job.GetSchedule()), t), state}
}

// detail returns the lines under the list about a suggestion or a job: what it does, when it runs next, how it last ran and what went
// wrong. Its facts follow.
func (j *jobs) detail(i int) []string {
	t := j.kit.Env.Theme
	g, job := j.row(i)
	if g != nil {
		return []string{drawable(g.GetDescription())}
	}
	if job == nil {
		return nil
	}
	var lines []string
	if job.GetMeaning() != "" {
		lines = append(lines, render.Dim(drawable(job.GetMeaning())+" "+runsWords(job.GetNextRuns()), t))
	}
	if last := timeOf(job.GetLastRun()); !last.IsZero() {
		lines = append(lines, render.Dim(fmt.Sprintf("Last ran %s and %s.", strs.Relative(last), plain(job.GetLastSaid())), t))
	}
	if streak := job.GetFailureStreak(); streak > 1 {
		lines = append(lines, render.Warm("It failed its last "+strs.Count(int(streak), "run")+" in a row.", t))
	}
	if incident := job.GetIncident(); incident != nil {
		lines = append(lines, render.Warm(incidentWords(incident), t))
	}
	if said := apartWords(job); said != "" {
		lines = append(lines, render.Warm(said, t))
	}
	for _, said := range pausedWords(job) {
		lines = append(lines, render.Dim(said, t))
	}
	if job.GetLastError() != "" {
		lines = append(lines, render.Warm(strs.Full(drawable(job.GetLastError())), t))
	}
	if job.GetLastDeliveryError() != "" {
		lines = append(lines, render.Warm(strs.Full(drawable(job.GetLastDeliveryError())), t))
	}
	if job.GetPausedReason() != "" && job.GetState() == "paused" {
		lines = append(lines, render.Dim(strs.Full(drawable(job.GetPausedReason())), t))
	}
	return lines
}

// facts returns a suggestion's or a job's labeled values: where it came from or how it runs, where it delivers, its skills, model and
// session, when it was created, and its prompt.
func (j *jobs) facts(i int) []render.Fact {
	g, job := j.row(i)
	if g != nil {
		from := "A starter icebath offers"
		if g.GetSource() == "agent" {
			from = "The agent suggested it"
		}
		return []render.Fact{{Label: "From", Value: from}, {Label: "Schedule", Value: plain(g.GetSchedule())},
			{Label: "Prompt", Value: render.Untab(strings.TrimSpace(drawable(g.GetPrompt())))}}
	}
	if job == nil {
		return nil
	}
	session, created := "", ""
	if job.GetAttach() {
		session = "One shared session"
	}
	if made := timeOf(job.GetCreated()); !made.IsZero() {
		created = strs.Relative(made)
	}
	skills := make([]string, len(job.GetSkills()))
	for i, skill := range job.GetSkills() {
		skills[i] = plain(skill)
	}
	return []render.Fact{{Label: "Schedule", Value: plain(job.GetRepeat())}, {Label: "Delivers to", Value: plain(j.places.Said(job.GetDeliver()))},
		{Label: "Skills", Value: strings.Join(skills, ", ")}, {Label: "Model", Value: plain(job.GetModel())}, {Label: "Session", Value: session},
		{Label: "Created", Value: created}, {Label: "Prompt", Value: render.Untab(strings.TrimSpace(drawable(job.GetPrompt())))}}
}

// load reads the jobs and the waiting suggestions, then runs then. A read that answers after a later read was asked is dropped, and a
// failed read raises its reason once as a toast.
func (j *jobs) load(then func() tea.Cmd) tea.Cmd {
	read := j.places == nil
	j.asked++
	at := j.asked
	return tui.Async(func() func() tea.Cmd {
		listed, err := j.service.List(j.kit.Env.Ctx, &cronv1.ListRequest{Profile: j.profile})
		suggested, serr := j.service.Suggestions(j.kit.Env.Ctx, &cronv1.SuggestionsRequest{Profile: j.profile})
		var places runnerapp.Places
		var perr error
		if read {
			places, perr = runnerapp.ReadPlaces(j.kit.Env.Ctx, j.runners, j.profile)
		}
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > j.heard {
				j.heard = at
				if j.reading {
					j.reading = false
					j.hub.Quiet()
				}
				if places != nil {
					j.places = places
				}
				j.loaded, j.err = true, cmp.Or(err, serr, perr)
				if err == nil {
					j.jobs = listed.GetJobs()
					j.scheduler = listed.GetScheduler()
				}
				if serr == nil {
					j.suggestions = suggested.GetSuggestions()
				}
				j.gen++
				j.list.Refresh()
				// The rows that were read stay, and the list shows the static failed text only when it has no rows.
				if j.err != nil {
					cmds = append(cmds, j.hub.Fail(lang.Reason(j.err)))
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// What can be done with a job, picked from a list
func (j *jobs) menu(job *cronv1.Job) tea.Cmd {
	return j.kit.PickFrom(j.hub, plain(job.GetTitle()), j.about(job), "Open", j.offered(job), "",
		func(choice tui.Choice) tea.Cmd {
			switch choice.ID {
			case "edit":
				return j.edit(job)
			case "run":
				return j.run(job, "")
			case "context":
				return j.kit.Ask(j.hub, "Run with context", cards.Field{ID: "context", Label: "Context"}, "Run",
					func(text string) tea.Cmd { return j.run(job, text) })
			case "cancel":
				return j.call("Stopping...", func() (*cronv1.JobResponse, error) {
					return j.service.Cancel(j.kit.Env.Ctx, &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()})
				})
			case "session":
				return tea.Batch(j.hub.Leave(), j.kit.OpenSession(j.profile, job.GetSession()))
			case "pause", "resume":
				return j.toggle(job)
			case "pause_until":
				return j.until(job)
			case "runs":
				return j.runs(job)
			case "attempts":
				return j.attempts(job)
			case "incidents":
				return j.incidents(job)
			case "ack":
				return j.ack(job.GetIncident())
			case "lift":
				return j.lift(job.GetHeldBy())
			case "notes":
				return j.notes(job)
			case "remove":
				return j.remove(job)
			}
			return nil
		})
}

// about returns the line over a job's choices: its schedule and where it delivers
func (j *jobs) about(job *cronv1.Job) []string {
	return []string{plain(job.GetSchedule()) + " · " + plain(j.places.Said(job.GetDeliver()))}
}

// offered returns what can be done with a job in its state
func (j *jobs) offered(job *cronv1.Job) []tui.Choice {
	choices := []tui.Choice{
		{ID: "edit", Title: "Edit", Detail: "Change the prompt, schedule and delivery settings"},
		{ID: "run", Title: "Run", Detail: "Run once now without changing the schedule"},
		{ID: "context", Title: "Run with context", Detail: "Run once with extra context"},
	}
	// A job that made all its runs is scheduled again by changing its schedule, not resumed
	switch job.GetState() {
	case "scheduled":
		choices = append(choices, tui.Choice{ID: "pause", Title: "Pause", Detail: "Pause scheduled runs"},
			tui.Choice{ID: "pause_until", Title: "Pause until", Detail: "Pause until a chosen time"})
	case "paused":
		choices = append(choices,
			tui.Choice{ID: "resume", Title: "Resume", Detail: "Resume the schedule and apply the missed-run policy"},
			tui.Choice{ID: "pause_until", Title: "Resume at", Detail: "Resume automatically at a chosen time"})
	case "completed":
		if strings.HasPrefix(job.GetSchedule(), "once") {
			choices = append(choices, tui.Choice{ID: "pause_until", Title: "Run again at", Detail: "Schedule another run for this one-time job"})
		}
	}
	if job.GetAttach() && job.GetSession() != "" {
		choices = append(choices, tui.Choice{ID: "session", Title: "Session", Detail: "Open the job's session"})
	}
	if job.GetIncident() != nil {
		choices = append(choices, tui.Choice{ID: "ack", Title: "Acknowledge", Detail: "Silence notifications for the current incident"})
	}
	if job.GetHeldBy() != "" {
		choices = append(choices, tui.Choice{ID: "lift", Title: "Lift delay",
			Detail: "Run " + plain(job.GetHeldBy()) + " jobs again before its limit lifts"})
	}
	choices = append(choices,
		tui.Choice{ID: "incidents", Title: "Incidents", Detail: "View failures, times and notification status"},
		tui.Choice{ID: "runs", Title: "Runs", Detail: "View saved inputs and outputs"},
		tui.Choice{ID: "attempts", Title: "Attempts", Detail: "View recorded attempts and results"},
		tui.Choice{ID: "notes", Title: "Notepad", Detail: "Notes shared across runs"},
		tui.Choice{ID: "remove", Title: "Remove", Detail: "Delete the job, run history and notes", Group: "Danger"})
	if job.GetRunning() {
		choices = slices.Insert(choices, 1, tui.Choice{ID: "cancel", Title: "Stop", Detail: "Stop the current run"})
	}
	return choices
}

// call runs a call about a job, showing busy text meanwhile, then shows the answer's message and reads the list again
func (j *jobs) call(busy string, call func() (*cronv1.JobResponse, error)) tea.Cmd {
	j.hub.Busy(busy)
	return tui.Call(j.hub, call, func(response *cronv1.JobResponse) tea.Cmd {
		return tea.Batch(j.hub.Done(response.GetJob().GetTitle()+": "+response.GetMessage()), j.load(nil))
	})
}

// send runs the call for a form and blocks a second send until the answer comes. A failure shows along the bottom and keeps the typed
// values in the form, and a success runs then with the result
func send[R any](hub *cards.Hub, form *cards.Form, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	form.SetBusy(true)
	return tui.Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				return hub.Fail(lang.Reason(err))
			}
			return then(result)
		}
	})
}

func (j *jobs) run(job *cronv1.Job, context string) tea.Cmd {
	return j.call("Starting "+plain(job.GetTitle())+"...", func() (*cronv1.JobResponse, error) {
		return j.service.Run(j.kit.Env.Ctx, &cronv1.RunRequest{Profile: j.profile, Id: job.GetId(), Context: context})
	})
}

func (j *jobs) toggle(job *cronv1.Job) tea.Cmd {
	busy := "Resuming..."
	if job.GetState() == "scheduled" {
		busy = "Pausing..."
	}
	return j.call(busy, func() (*cronv1.JobResponse, error) {
		request := &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()}
		if job.GetState() == "scheduled" {
			return j.service.Pause(j.kit.Env.Ctx, request)
		}
		return j.service.Resume(j.kit.Env.Ctx, request)
	})
}

// removing is the question asked along the bottom of the list before the job goes
func removing(job *cronv1.Job) cards.Question {
	return cards.Question{Text: "Remove " + plain(job.GetTitle()) + "? Its runs and notepad go with it.", Verb: "Remove", Deletes: true}
}

// Removes the job after the question asked along the bottom of the list
func (j *jobs) remove(job *cronv1.Job) tea.Cmd {
	j.list.Confirm(removing(job),
		func() tea.Cmd {
			return tea.Batch(j.hub.PopTo(j.list), j.call("Removing...", func() (*cronv1.JobResponse, error) {
				return j.service.Remove(j.kit.Env.Ctx, &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()})
			}))
		})
	return j.hub.PopTo(j.list)
}

func yamlOf(value string) string {
	out, _ := yaml.Marshal(value)
	return strings.TrimSpace(string(out))
}

func fromYAML(value string) string {
	var out string
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// lengthOf reads a length of time typed in a field, such as 10m, as seconds. Blank text gives zero, and text that is not a length of time
// gives false
func lengthOf(text string) (int64, bool) {
	if text = strings.TrimSpace(text); text == "" {
		return 0, true
	}
	length, ok := runner.Interval(text)
	return int64(length / time.Second), ok
}

// lengthText writes a count of seconds the way a field shows it, such as 10 minutes, or returns empty text when the count is zero or less
func lengthText(seconds int64) string {
	if seconds <= 0 {
		return ""
	}
	return strs.Span(time.Duration(seconds) * time.Second)
}

// catchUps lists what a job does with the runs it missed. A job without one follows the jobs settings.
var catchUps = []cards.Choice{{Value: "run", Label: "Run"}, {Value: "skip", Label: "Skip"}}

// speeds lists how fast the provider serves a job's runs. A job without one follows the jobs settings' Speed.
var speeds = []cards.Choice{{Value: "normal", Label: "Normal"}, {Value: "slow", Label: "Slow"}, {Value: "fast", Label: "Fast"},
	{Value: "ultrafast", Label: "Ultrafast"}}

// noToolsets is the choice that holds a job's runs to no toolset at all.
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Runs can't use any tools."}

// The form of a job, a new one when nil, the profile's skills and toolsets read off the UI loop first for its lists to pick from
func (j *jobs) edit(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading the skills and toolsets...")
	return tui.Async(func() func() tea.Cmd {
		skills := known.Skills(j.kit.Env.Ctx, j.skills, j.profile)
		toolsets := known.Toolsets(j.kit.Env.Ctx, j.tools, j.profile)
		return func() tea.Cmd {
			j.hub.Quiet()
			return j.form(job, skills, toolsets)
		}
	})
}

// form is a job's form, or a new job's for nil.
// Its lists pick from the given skills, toolsets and jobs.
func (j *jobs) form(job *cronv1.Job, skills, toolsets []cards.Choice) tea.Cmd {
	creating := job == nil
	if creating {
		job = &cronv1.Job{Deliver: runner.FromOrigin}
	}
	fields := j.fields(job, creating, skills, toolsets)
	title := "Edit " + plain(job.GetTitle())
	if creating {
		title = "New job"
	}
	form := cards.NewForm(j.kit.Env, cards.FormSpec{
		Title:  title,
		Fields: fields,
		Submit: map[bool]string{true: "Schedule", false: "Save"}[creating],
		Pick: func(f *cards.Form, field cards.Field) tea.Cmd {
			ask := tui.Ask{Title: field.Label, Key: field.ID, Values: map[string]string{field.ID: yamlOf(f.Values()[field.ID])},
				Profile: j.profile, Done: func(values map[string]string) tea.Cmd { return f.Commit(field.ID, fromYAML(values[field.ID])) }}
			cmd, _ := j.kit.Choose(j.hub, runnerconfig.PickDeliver, ask)
			return cmd
		},
		Changed: func(f *cards.Form, field cards.Field) tea.Cmd {
			if field.ID != "schedule" && field.ID != "timezone" {
				return nil
			}
			values := f.Values()
			return j.preview(f, values["schedule"], values["timezone"], job.GetId())
		},
		Closed: func(*cards.Form) tea.Cmd {
			j.unpreview()
			return nil
		},
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			// Sending the form drops a preview still being read
			j.unpreview()
			changes, problem := j.changes(fields, values, creating)
			switch {
			case problem != "":
				return j.hub.Fail(problem)
			case proto.Equal(changes, &cronv1.Changes{}):
				return j.hub.Pop()
			}
			request := &cronv1.SaveRequest{Profile: j.profile, Id: job.GetId(), Changes: changes}
			j.hub.Busy("Saving...")
			return send(j.hub, f, func() (*cronv1.SaveResponse, error) {
				return j.service.Save(j.kit.Env.Ctx, request)
			}, func(saved *cronv1.SaveResponse) tea.Cmd {
				verb := "Saved "
				if creating {
					verb = "Scheduled "
				}
				return tea.Batch(j.hub.PopTo(j.list), j.hub.Done(verb+saved.GetJob().GetTitle()+j.next(saved.GetJob())), j.load(nil))
			})
		},
	})
	return j.hub.Push(form)
}

// fields returns the fields of a job's form, of a new job's when creating. A field opens with the job's stored text made safe to draw, and
// a field the user leaves as it opened changes nothing (changes). The lists pick from the given skills and toolsets and from the other jobs,
// and every choice and every item outside the choices reads safe to draw too, while the values the form sends stay as they are stored
func (j *jobs) fields(job *cronv1.Job, creating bool, skills, toolsets []cards.Choice) []cards.Field {
	held := ""
	switch {
	case job.GetRestricted() && len(job.GetToolsets()) > 0:
		held = cards.ItemsValue(job.GetToolsets())
	case job.GetRestricted():
		held = cards.ItemsValue([]string{noToolsets.Value})
	}
	var others []cards.Choice
	for _, other := range j.jobs {
		if other.GetId() != job.GetId() {
			others = append(others, cards.Choice{Value: other.GetId(), Label: plain(other.GetTitle())})
		}
	}
	repeat := ""
	if job.GetRepeatTimes() > 0 {
		repeat = strconv.Itoa(int(job.GetRepeatTimes()))
	}
	said := func(value string) string { return plain(j.places.Said(value)) }
	fields := []cards.Field{
		{ID: "name", Label: "Name", Value: drawable(job.GetName())},
		{ID: "prompt", Label: "Prompt", Value: drawable(job.GetPrompt()), Required: creating && len(job.GetSkills()) == 0,
			Help: "Each run starts fresh, so say everything it needs."},
		{ID: "schedule", Label: "Schedule", Value: drawable(job.GetSchedule()), Required: true},
		{ID: "deliver", Label: "Deliver", Kind: cards.FieldChoice, Value: job.GetDeliver(), Picked: true, Says: said},
		{ID: "skills", Label: "Skills", Kind: cards.FieldList, Value: cards.ItemsValue(job.GetSkills()), Choices: safeChoices(skills), Says: plain,
			Adding: "Add a skill"},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(job.GetWritable()), Path: cards.PathFolder,
			Says: plain, Adding: "Add a folder", Help: "Folders runs may write to."},
		{ID: "continuity", Label: "Continuity", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetContinuity()),
			Help: "Give each run the previous result so it can avoid repeating the same information."},
		{ID: "attach", Label: "One session", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetAttach()),
			Help: "Keep all runs in one session. Open it to read earlier runs or reply."},
		{ID: "repeat_times", Label: "Runs", Kind: cards.FieldNumber, Value: repeat, More: true},
		{ID: "failure_deliver", Label: "Failures to", Kind: cards.FieldChoice, Value: job.GetFailureDeliver(), Picked: true, More: true,
			Says: said},
		{ID: "model", Label: "Model", Value: drawable(job.GetModel()), More: true},
		{ID: "provider", Label: "Provider", Value: drawable(job.GetProvider()), More: true},
		{ID: "pinned", Label: "Pinned", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetPinned()), More: true,
			Help: "Lock the job to the current main model, so later main model changes do not affect it. It never falls back to " +
				"other models."},
		{ID: "effort", Label: "Effort", Value: drawable(job.GetEffort()), More: true},
		{ID: "speed", Label: "Speed", Kind: cards.FieldChoice, Value: job.GetSpeed(), Choices: speeds, Unset: true, More: true, Says: plain,
			Help: "Slow is cheaper, for a job that can wait."},
		{ID: "limit", Label: "Limit", Value: lengthText(job.GetLimit()), More: true,
			Help: "Time limit for a run."},
		{ID: "workdir", Label: "Folder", Value: drawable(job.GetWorkdir()), Path: cards.PathFolder, More: true},
		{ID: "toolsets", Label: "Toolsets", Kind: cards.FieldList, Value: held, Choices: append([]cards.Choice{noToolsets}, safeChoices(toolsets)...),
			Says: plain, More: true, Adding: "Add a toolset", Help: "The only toolsets runs may use."},
		{ID: "script", Label: "Script", Value: drawable(job.GetScript()), More: true,
			Help: "A script from the profile's scripts folder that runs first. The agent gets its output."},
		{ID: "interpreter", Label: "Interpreter", Value: drawable(job.GetInterpreter()), More: true},
		{ID: "no_agent", Label: "Agentless", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetNoAgent()), More: true,
			Help: "Send the script's output without calling a model. If the output is empty, send nothing."},
		{ID: "monitor", Label: "Monitor", Value: drawable(job.GetMonitor()), More: true,
			Help: "Run the job only when the monitor output changes."},
		{ID: "context_from", Label: "Reads", Kind: cards.FieldList, Value: cards.ItemsValue(job.GetContextFrom()), Choices: others, Says: plain,
			More: true, Adding: "Add a job", Help: "Give each run the latest result from each selected job."},
		{ID: "catch_up", Label: "Catchup", Kind: cards.FieldChoice, Value: job.GetCatchUp(), Choices: catchUps, Unset: true, More: true,
			Says: plain, Help: "Choose how to handle missed runs. Leave empty to use the default for scheduled jobs."},
		{ID: "grace", Label: "Grace", Value: lengthText(job.GetGrace()), More: true,
			Help: "Skip a run if it is late by more than this amount."},
		{ID: "timezone", Label: "Zone", Value: drawable(job.GetTimezone()), More: true},
	}
	if creating {
		fields = append(fields, cards.Field{ID: "paused", Label: "Start paused", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Create the job now. It won't run on its schedule until you resume it."})
	}
	return fields
}

// safeChoices returns choices that another service listed, such as the profile's skills, with each label on one line and each meaning safe
// to draw. The values stay as they are, because the form sends them
func safeChoices(choices []cards.Choice) []cards.Choice {
	out := make([]cards.Choice, len(choices))
	for i, c := range choices {
		out[i] = cards.Choice{Value: c.Value, Label: plain(c.Label), Meaning: drawable(c.Meaning)}
	}
	return out
}

// changes returns what the form changes in the job: every field that differs from its first value, and every field filled in for a new
// job. On a bad value it returns the problem instead
func (j *jobs) changes(fields []cards.Field, values map[string]string, creating bool) (*cronv1.Changes, string) {
	changes := &cronv1.Changes{}
	for _, fd := range fields {
		value := strings.TrimSpace(values[fd.ID])
		if (!creating && value == strings.TrimSpace(fd.Value)) || (creating && value == "") {
			continue
		}
		switch fd.ID {
		case "name":
			changes.Name = proto.String(value)
		case "prompt":
			changes.Prompt = proto.String(value)
		case "schedule":
			changes.Schedule = proto.String(value)
		case "deliver":
			changes.Deliver = proto.String(value)
		case "failure_deliver":
			changes.FailureDeliver = proto.String(value)
		case "skills":
			changes.Skills = &cronv1.Names{Names: cards.ItemsOf(value)}
		case "writable":
			changes.Writable = &cronv1.Names{Names: cards.ItemsOf(value)}
		case "continuity":
			changes.Continuity = proto.Bool(value == "true")
		case "attach":
			changes.Attach = proto.Bool(value == "true")
		case "context_from":
			changes.ContextFrom = &cronv1.Names{Names: cards.ItemsOf(value)}
		case "repeat_times":
			n, err := strconv.Atoi(cmp.Or(value, "0"))
			if err != nil || n < 0 {
				return nil, "Runs must be a whole number, or empty for no end."
			}
			changes.RepeatTimes = proto.Int32(int32(n))
		case "model":
			changes.Model = proto.String(value)
		case "provider":
			changes.Provider = proto.String(value)
		case "pinned":
			// A new job is pinned only when asked. Only an existing job can be unpinned
			if creating && value != "true" {
				continue
			}
			changes.Pinned = proto.Bool(value == "true")
		case "paused":
			if value == "true" {
				changes.Paused = proto.Bool(true)
			}
		case "effort":
			changes.Effort = proto.String(value)
		case "speed":
			changes.Speed = proto.String(value)
		case "limit":
			seconds, ok := lengthOf(value)
			if !ok {
				return nil, "The limit must be a length of time in s, m or h, or empty for no limit."
			}
			changes.Limit = proto.Int64(seconds)
		case "grace":
			seconds, ok := lengthOf(value)
			if !ok {
				return nil, "Grace must be a length of time in s, m or h, or empty to work it out from the schedule."
			}
			changes.Grace = proto.Int64(seconds)
		case "catch_up":
			changes.CatchUp = proto.String(value)
		case "workdir":
			changes.Workdir = proto.String(value)
		case "toolsets":
			// Toolsets picked hold the runs to them, and None holds them to no tool at all
			names := cards.ItemsOf(value)
			toolsets := &cronv1.Toolsets{Restricted: len(names) > 0}
			if !slices.Contains(names, noToolsets.Value) {
				toolsets.Names = names
			}
			changes.Toolsets = toolsets
		case "script":
			changes.Script = proto.String(value)
		case "interpreter":
			changes.Interpreter = proto.String(value)
		case "no_agent":
			changes.NoAgent = proto.Bool(value == "true")
		case "monitor":
			changes.Monitor = proto.String(value)
		case "timezone":
			changes.Timezone = proto.String(value)
		}
	}
	return changes, ""
}

// When the job runs next, as the end of a sentence about it
func (j *jobs) next(job *cronv1.Job) string {
	if job.GetNextRun() == nil {
		return "."
	}
	return ", next " + strs.Relative(timeOf(job.GetNextRun())) + "."
}

// preview says along the bottom what the schedule as typed in the form means and its next three runs (schedules.go), or why it can't be
// read in words that name the field, beside a spinner while it is read. The answer to a preview asked before another, or before the form
// was sent or left, is dropped, and so is one that comes while another view is over the form, which says its own things along the bottom
func (j *jobs) preview(f *cards.Form, schedule, timezone, id string) tea.Cmd {
	if strings.TrimSpace(schedule) == "" {
		return nil
	}
	j.previewed++
	at := j.previewed
	j.previewing = true
	j.hub.Busy("Reading when it runs...")
	return tui.Async(func() func() tea.Cmd {
		previewed, err := j.service.Preview(j.kit.Env.Ctx, &cronv1.PreviewRequest{Profile: j.profile, Schedule: schedule, Timezone: timezone,
			Job: id})
		return func() tea.Cmd {
			if at != j.previewed {
				return nil
			}
			j.previewing = false
			if j.hub.Top() != wm.Card(f) {
				return nil
			}
			switch {
			case err != nil:
				return j.hub.Fail(lang.Reason(err))
			case previewed.GetProblem() != "":
				return j.hub.Fail(strs.Full(previewed.GetProblem()))
			}
			return j.hub.Say(previewWords(previewed), cards.NoteInfo)
		}
	})
}

// unpreview drops the answer to a preview still being read, and clears the note along the bottom about it
func (j *jobs) unpreview() {
	j.previewed++
	if j.previewing {
		j.previewing = false
		j.hub.Quiet()
	}
}

// runs lists a job's saved runs. Each run opens to show its input and answer
func (j *jobs) runs(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading runs for " + plain(job.GetTitle()) + "...")
	return tui.Call(j.hub, func() (*cronv1.OutputsResponse, error) {
		return j.service.Outputs(j.kit.Env.Ctx, &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()})
	}, func(listed *cronv1.OutputsResponse) tea.Cmd {
		j.hub.Quiet()
		outputs := listed.GetOutputs()
		if len(outputs) == 0 {
			return j.hub.Done("No saved runs for " + job.GetTitle() + ".")
		}
		choices := make([]tui.Choice, len(outputs))
		for i, out := range outputs {
			choices[i] = tui.Choice{ID: out.GetPath(), Title: strs.Relative(out.GetAt().AsTime()), Detail: strs.Size(float64(out.GetSize()))}
		}
		return j.kit.PickFrom(j.hub, plain(job.GetTitle())+" runs", nil, "Read", choices, "", func(choice tui.Choice) tea.Cmd {
			j.hub.Busy("Reading the run...")
			return tui.Call(j.hub, func() (*cronv1.OutputResponse, error) {
				return j.service.Output(j.kit.Env.Ctx, &cronv1.OutputRequest{Profile: j.profile, Id: job.GetId(), Path: choice.ID})
			}, func(read *cronv1.OutputResponse) tea.Cmd {
				j.hub.Quiet()
				return j.hub.Push(j.output(job.GetTitle()+" · "+choice.Title, read.GetText()))
			})
		})
	})
}

// output returns the page for a saved run under its title. The run's input and answer are the job's prompt and the model's words, made
// safe to draw before they are read as markdown. Its markdown is drawn again only when the page width or the look changes
func (j *jobs) output(title, text string) *cards.Page {
	title, text = plain(title), drawable(text)
	width := 0
	var look theme.ID
	var drawn []string
	return cards.NewPage(j.kit.Env, cards.PageSpec{Title: title, Key: "cron.output", Lines: func(w int) []string {
		if w != width || look != j.kit.Env.Theme.ID() || drawn == nil {
			width, look = w, j.kit.Env.Theme.ID()
			drawn = j.markdown.Lines(text, w, j.kit.Env.Theme)
		}
		return drawn
	}})
}

// notes opens a job's notepad to change or remove each note and to add new ones
func (j *jobs) notes(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading the notepad...")
	return tui.Call(j.hub, func() (*cronv1.NotesResponse, error) {
		return j.service.Notes(j.kit.Env.Ctx, &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()})
	}, func(read *cronv1.NotesResponse) tea.Cmd {
		j.hub.Quiet()
		notes := read.GetNotes()
		return j.kit.PickFrom(j.hub, plain(job.GetTitle())+" notepad", nil, "Open",
			noteChoices(notes), "", func(choice tui.Choice) tea.Cmd {
				return j.hub.Push(j.note(job, notes, choice.ID))
			})
	})
}

// noteChoices returns the notepad's choices: adding a note, then each note by its key with its value as the detail, both safe to draw
func noteChoices(notes map[string]string) []tui.Choice {
	choices := []tui.Choice{{ID: "", Title: "Add", Detail: "A key and its value the job's runs read"}}
	for _, key := range slices.Sorted(maps.Keys(notes)) {
		choices = append(choices, tui.Choice{ID: key, Title: plain(key), Detail: drawable(notes[key]), Group: "Notes"})
	}
	return choices
}

// note returns the form of the job's note under key, or of a new note for an empty key. The key and the value open safe to draw, and a
// field left as it opened keeps the stored key or value (noteChange)
func (j *jobs) note(job *cronv1.Job, notes map[string]string, key string) *cards.Form {
	return cards.NewForm(j.kit.Env, cards.FormSpec{
		Title: map[bool]string{true: "New note", false: "Note " + plain(key)}[key == ""],
		Fields: []cards.Field{
			{ID: "key", Label: "Key", Value: plain(key), Required: true},
			{ID: "value", Label: "Value", Value: drawable(notes[key])},
		},
		Submit: "Save",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			typed, value, renamed := noteChange(notes, key, values)
			j.hub.Busy("Saving...")
			return send(j.hub, f, func() (*cronv1.NotesResponse, error) {
				// A note given another key is kept under it before the old key goes, so a refused key loses nothing
				saved, err := j.service.Note(j.kit.Env.Ctx, &cronv1.NoteRequest{Profile: j.profile, Id: job.GetId(), Key: typed, Value: value})
				if err != nil || !renamed {
					return saved, err
				}
				return j.service.Note(j.kit.Env.Ctx, &cronv1.NoteRequest{Profile: j.profile, Id: job.GetId(), Key: key})
			}, func(*cronv1.NotesResponse) tea.Cmd {
				return tea.Batch(j.hub.PopTo(j.list), j.hub.Done("Notepad saved."))
			})
		},
	})
}

// noteChange returns the key and the value to save from the values of the form of the note under key, an empty key for a new note, and
// whether the note moves to another key, which then removes the note under the old key. A key or a value left as the form opened it, safe
// to draw, keeps the stored key or value, so a note never changes only because the form showed it
func noteChange(notes map[string]string, key string, values map[string]string) (string, string, bool) {
	typed, value := values["key"], values["value"]
	moved := key != "" && strings.TrimSpace(typed) != plain(key)
	if key != "" && !moved {
		typed = key
	}
	if value == drawable(notes[key]) {
		value = notes[key]
	}
	return typed, value, moved
}

// Blueprints to start from, each filled in with a form of its slots
func (j *jobs) blueprints() tea.Cmd {
	j.hub.Busy("Reading the blueprints...")
	return tui.Call(j.hub, func() (*cronv1.BlueprintsResponse, error) {
		return j.service.Blueprints(j.kit.Env.Ctx, &cronv1.BlueprintsRequest{Profile: j.profile})
	}, func(listed *cronv1.BlueprintsResponse) tea.Cmd {
		j.hub.Quiet()
		byKey := map[string]*cronv1.Blueprint{}
		for _, b := range listed.GetBlueprints() {
			byKey[b.GetKey()] = b
		}
		return j.kit.PickFrom(j.hub, "Blueprints", nil, "Fill in", blueprintChoices(listed.GetBlueprints()), "", func(choice tui.Choice) tea.Cmd {
			return j.fill(byKey[choice.ID])
		})
	})
}

// blueprintChoices returns a choice for each blueprint under its category, with its description and the plugin it comes from as the
// detail. A plugin wrote every one of these words, so each is made safe to draw
func blueprintChoices(blueprints []*cronv1.Blueprint) []tui.Choice {
	choices := make([]tui.Choice, 0, len(blueprints))
	for _, b := range blueprints {
		detail := drawable(b.GetDescription())
		if b.GetPlugin() != "" {
			detail = strings.TrimSpace(detail + " From " + plain(b.GetPlugin()) + ".")
		}
		choices = append(choices, tui.Choice{ID: b.GetKey(), Title: plain(b.GetTitle()), Detail: detail, Group: strs.Capital(plain(b.GetCategory()))})
	}
	return choices
}

// slots returns the fields of a blueprint's form: the new job's name, a field for each slot, and where the job delivers. The plugin's
// title, labels, help, defaults and options open safe to draw, and the form sends what it shows. An option keeps its value, and a choice
// field opens on the default option, which reads safe to draw when it is none of the options
func (j *jobs) slots(b *cronv1.Blueprint) []cards.Field {
	fields := []cards.Field{{ID: "_name", Label: "Name", Value: drawable(b.GetTitle())}}
	for _, slot := range b.GetSlots() {
		field := cards.Field{ID: slot.GetName(), Label: plain(slot.GetLabel()), Value: drawable(slot.GetDefault()), Help: drawable(slot.GetHelp()),
			Required: !slot.GetOptional()}
		switch options := slot.GetOptions(); {
		case len(options) > 0 && slot.GetStrict():
			// Only the options are taken, so the field picks from them
			field.Kind, field.Unset, field.Value, field.Says = cards.FieldChoice, slot.GetOptional(), slot.GetDefault(), plain
			for _, option := range options {
				field.Choices = append(field.Choices, cards.Choice{Value: option, Label: strs.Capital(plain(option))})
			}
		}
		fields = append(fields, field)
	}
	said := func(value string) string { return plain(j.places.Said(value)) }
	return append(fields, cards.Field{ID: "_deliver", Label: "Deliver", Kind: cards.FieldChoice, Value: cmp.Or(b.GetDeliver(), runner.FromOrigin),
		Picked: true, Says: said})
}

func (j *jobs) fill(b *cronv1.Blueprint) tea.Cmd {
	form := cards.NewForm(j.kit.Env, cards.FormSpec{
		Title:  plain(b.GetTitle()),
		Intro:  []string{drawable(b.GetDescription())},
		Fields: j.slots(b),
		Submit: "Schedule",
		Pick: func(f *cards.Form, field cards.Field) tea.Cmd {
			if field.ID != "_deliver" {
				choices := make([]tui.Choice, len(field.Choices))
				for i, c := range field.Choices {
					choices[i] = tui.Choice{ID: c.Value, Title: c.Label}
				}
				return j.kit.Pick(j.hub, field.Label, "Choose", choices, f.Values()[field.ID], func(c tui.Choice) tea.Cmd {
					return f.Commit(field.ID, c.ID)
				})
			}
			ask := tui.Ask{Title: field.Label, Key: field.ID, Values: map[string]string{field.ID: yamlOf(f.Values()[field.ID])},
				Profile: j.profile, Done: func(values map[string]string) tea.Cmd { return f.Commit(field.ID, fromYAML(values[field.ID])) }}
			cmd, _ := j.kit.Choose(j.hub, runnerconfig.PickDeliver, ask)
			return cmd
		},
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			slots := map[string]string{}
			for key, value := range values {
				if !strings.HasPrefix(key, "_") {
					slots[key] = value
				}
			}
			j.hub.Busy("Scheduling...")
			return send(j.hub, f, func() (*cronv1.SaveResponse, error) {
				return j.service.Fill(j.kit.Env.Ctx, &cronv1.FillRequest{Profile: j.profile, Key: b.GetKey(), Values: slots,
					Deliver: values["_deliver"], Name: values["_name"]})
			}, func(saved *cronv1.SaveResponse) tea.Cmd {
				return tea.Batch(j.hub.PopTo(j.list), j.hub.Done("Scheduled "+saved.GetJob().GetTitle()+j.next(saved.GetJob())), j.load(nil))
			})
		},
	})
	return j.hub.Push(form)
}

// suggested returns the lines over a suggestion's choices: what the agent says it does, when it runs and its prompt, each safe to draw
func suggested(g *cronv1.Suggestion) []string {
	return []string{drawable(g.GetDescription()), "Runs " + plain(g.GetSchedule()) + ".", drawable(g.GetPrompt())}
}

// Takes or dismisses a suggestion
func (j *jobs) suggestion(g *cronv1.Suggestion) tea.Cmd {
	return j.kit.PickFrom(j.hub, plain(g.GetTitle()), suggested(g), "Choose", []tui.Choice{
		{ID: "accept", Title: "Schedule", Detail: "Create the job (settings can be changed later)"},
		{ID: "dismiss", Title: "Dismiss", Detail: "Not offered again"},
	}, "", func(choice tui.Choice) tea.Cmd {
		request := &cronv1.SuggestionRequest{Profile: j.profile, Id: g.GetId()}
		if choice.ID == "dismiss" {
			j.hub.Busy("Dismissing...")
			return tui.Call(j.hub, func() (*cronv1.DismissResponse, error) {
				return j.service.Dismiss(j.kit.Env.Ctx, request)
			}, func(*cronv1.DismissResponse) tea.Cmd {
				return tea.Batch(j.hub.Done("Dismissed "+g.GetTitle()+"."), j.load(nil))
			})
		}
		j.hub.Busy("Scheduling...")
		return tui.Call(j.hub, func() (*cronv1.SaveResponse, error) {
			return j.service.Accept(j.kit.Env.Ctx, request)
		}, func(saved *cronv1.SaveResponse) tea.Cmd {
			return tea.Batch(j.hub.Done("Scheduled "+saved.GetJob().GetTitle()+j.next(saved.GetJob())), j.load(nil))
		})
	})
}
