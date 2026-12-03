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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the jobs
const Screen = "cron"

const jobsContext = "cron"

var jobKeys = []keys.Action{
	{ID: "cron.blueprints", Context: jobsContext, Label: "blueprints", Doc: "Schedule a job from a blueprint", Default: []string{"b"}},
	{ID: "cron.run", Context: jobsContext, Label: "run", Doc: "Run the job in hand now", Default: []string{"r"}},
	{ID: "cron.pause", Context: jobsContext, Label: "pause", Doc: "Pause or resume the job in hand", Default: []string{"p"}},
}

// What the argument of the screen opens over the list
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
		Short:   "Prompts the agent runs on a schedule, blueprints and suggestions",
		Slash:   []string{"cron"},
		Aliases: []string{"jobs"},
		Usage:   "[@profile] [new|blueprints]",
		Actions: jobKeys,
		Where:   map[string]string{jobsContext: "jobs"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&jobs{kit: kit, service: service, runners: runners, skills: skills, tools: tools, profile: name,
				markdown: render.NewMarkdown()}).open(rest)
		},
	}}
}

// The list of jobs of one profile, with the suggestions waiting above them
type jobs struct {
	kit     *tui.Kit
	service cronv1connect.CronServiceClient
	runners runnerv1connect.RunnerServiceClient
	// skills and tools read what a job's lists pick from
	skills skillsv1connect.SkillsServiceClient
	tools  toolsv1connect.ToolServiceClient
	// Profile the list was opened on, the one in use when empty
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
	// Count of the times the jobs read changed, and the rows of the list as last made from them
	gen   int
	table table
	// The note along the bottom says the jobs are being read, which it stops saying once they are
	reading bool
	// Count of the previews of a schedule asked, so the answer to one asked before another, or before the form was sent or closed, is
	// dropped; and whether the note along the bottom says one is being read
	previewed  int
	previewing bool
	// Places the jobs deliver to, which say their addresses in words, read with the first list
	places runnerapp.Places
	// Outside scheduler that decides when the jobs run, empty for this icebath's own clock, and why the one the settings name does not
	scheduler, unheld string
	// Providers whose limit holds jobs now, as the list was read last (holds.go)
	holds []*cronv1.Hold
}

// Rows of a list as last made and what they were made from: the generation of what they show and the look. Rows that tell how long ago
// something was are made again once a second; rows made again that read as before are handed back as the rows made before, so the list
// finds nothing changed, until the minute turns, when they go anew so the lines under the list that tell the time are asked for again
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

// Rows of the list: suggestions waiting first, then the jobs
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
		// The rows are made again only once the jobs or the look changed, and once a second for when each runs next, the very rows handed
		// back while they read the same
		Rows: func() [][]string {
			return j.table.of(j.gen, j.kit.Env.Theme.ID(), true, func() [][]string {
				t := j.kit.Env.Theme
				rows := make([][]string, 0, len(j.suggestions)+len(j.jobs))
				for _, g := range j.suggestions {
					rows = append(rows, []string{g.GetTitle(), render.Dim(g.GetSchedule(), t), render.Dim("Suggested", t)})
				}
				for _, job := range j.jobs {
					rows = append(rows, j.cells(job))
				}
				return rows
			})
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
		Empty: func() string {
			if !j.loaded {
				// The spinner along the bottom tells of the first read
				return ""
			}
			return tui.Waiting(j.loaded, j.err, "No jobs yet. Add one, or start from a blueprint.")
		},
		// What decides when the jobs run, said on the frame while it is an outside scheduler, and above the rows while the one the settings
		// name does not decide
		Status: func() string {
			if j.scheduler == "" {
				return ""
			}
			return "Run by " + j.scheduler
		},
		Banner: j.banner,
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
			// A job that made all its runs is not paused or resumed, only scheduled again by a change of its schedule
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

// Time of a stamp, zero for none
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// Cells of a job's row: what it is, when it runs and how it stands
func (j *jobs) cells(job *cronv1.Job) []string {
	t := j.kit.Env.Theme
	next := render.Relative(timeOf(job.GetNextRun()))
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
		state = render.Warm(fmt.Sprintf("Retry %d of %d, %s", job.GetRetryAttempt(), job.GetRetries(), render.Relative(timeOf(job.GetRetryAt()))), t)
	case job.GetLastStatus() == "error" && next != "":
		state = render.Warm("Failed last time, next "+next, t)
	case job.GetLastStatus() == "error":
		state = render.Warm("Failed last time", t)
	case next != "":
		state = "Next " + next
	}
	return []string{job.GetTitle(), render.Dim(job.GetSchedule(), t), state}
}

func (j *jobs) detail(i int) []string {
	t := j.kit.Env.Theme
	g, job := j.row(i)
	if g != nil {
		from := "A starter icebath offers"
		if g.GetSource() == "agent" {
			from = "The agent suggested it"
		}
		return []string{g.GetDescription(), "", render.Dim(from+". Runs "+g.GetSchedule()+".", t), strs.Clip(g.GetPrompt(), 300)}
	}
	if job == nil {
		return nil
	}
	facts := []string{"Runs " + job.GetRepeat(), "Delivers to " + j.places.Said(job.GetDeliver())}
	if len(job.GetSkills()) > 0 {
		facts = append(facts, "Skills "+strings.Join(job.GetSkills(), ", "))
	}
	if job.GetModel() != "" {
		facts = append(facts, "Model "+job.GetModel())
	}
	if job.GetAttach() {
		facts = append(facts, "One session")
	}
	if made := timeOf(job.GetCreated()); !made.IsZero() {
		facts = append(facts, "Made "+render.Relative(made))
	}
	lines := []string{render.Dim(strings.Join(facts, " · "), t)}
	if job.GetMeaning() != "" {
		lines = append(lines, render.Dim(job.GetMeaning()+" "+runsWords(job.GetNextRuns()), t))
	}
	if last := timeOf(job.GetLastRun()); !last.IsZero() {
		lines = append(lines, render.Dim(fmt.Sprintf("Last ran %s and %s.", render.Relative(last), job.GetLastSaid()), t))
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
		lines = append(lines, render.Warm(strs.Clip(strs.Full(job.GetLastError()), 300), t))
	}
	if job.GetLastDeliveryError() != "" {
		lines = append(lines, render.Warm(strs.Clip(job.GetLastDeliveryError(), 300), t))
	}
	if job.GetPausedReason() != "" && job.GetState() == "paused" {
		lines = append(lines, render.Dim(strs.Full(job.GetPausedReason()), t))
	}
	if prompt := strings.TrimSpace(job.GetPrompt()); prompt != "" {
		lines = append(lines, "", strs.Clip(prompt, 400))
	}
	return lines
}

// Reads the jobs and the suggestions waiting, then does what is given. A read that answers after one asked later is dropped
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
					j.scheduler, j.unheld = listed.GetScheduler(), listed.GetSchedulerProblem()
					j.holds = listed.GetHolds()
				}
				if serr == nil {
					j.suggestions = suggested.GetSuggestions()
				}
				j.gen++
				j.list.Refresh()
				// Rows that show while a part of them could not be read are kept, and why that part could not be read is said along the bottom
				if failed := cmp.Or(err, serr); failed != nil && len(j.jobs)+len(j.suggestions) > 0 {
					cmds = append(cmds, j.hub.Fail(tui.Reason(failed)))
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
	choices := []tui.Choice{
		{ID: "edit", Title: "Edit", Detail: "Its prompt, schedule, delivery and the rest"},
		{ID: "run", Title: "Run", Detail: "One run now in the background, the schedule kept"},
		{ID: "context", Title: "Run with context", Detail: "One run now, told something for that run alone"},
	}
	// A job that made all its runs is scheduled again by a change of its schedule, not resumed
	switch job.GetState() {
	case "scheduled":
		choices = append(choices, tui.Choice{ID: "pause", Title: "Pause", Detail: "Stop it running on its schedule until resumed"},
			tui.Choice{ID: "pause_until", Title: "Pause until", Detail: "Stop it until a time, when it resumes by itself"})
	case "paused":
		choices = append(choices,
			tui.Choice{ID: "resume", Title: "Resume", Detail: "Run it on its schedule again, a run missed meanwhile by its catch-up"},
			tui.Choice{ID: "pause_until", Title: "Resume at", Detail: "Have it resume by itself at a time"})
	case "completed":
		if strings.HasPrefix(job.GetSchedule(), "once") {
			choices = append(choices, tui.Choice{ID: "pause_until", Title: "Run again at", Detail: "Have this one-time job run once more at a time"})
		}
	}
	if job.GetAttach() && job.GetSession() != "" {
		choices = append(choices, tui.Choice{ID: "session", Title: "Session", Detail: "Open the session its runs go on in"})
	}
	if job.GetIncident() != nil {
		choices = append(choices, tui.Choice{ID: "ack", Title: "Acknowledge", Detail: "Stop telling the failures of its open incident"})
	}
	if job.GetHeldBy() != "" {
		choices = append(choices, tui.Choice{ID: "lift", Title: "Lift hold",
			Detail: "Run the jobs of " + job.GetHeldBy() + " again before its limit lifts"})
	}
	choices = append(choices,
		tui.Choice{ID: "incidents", Title: "Incidents", Detail: "Each kind of failure it had, when, and whether it is told"},
		tui.Choice{ID: "runs", Title: "Runs", Detail: "What each kept run was given and answered"},
		tui.Choice{ID: "attempts", Title: "Attempts", Detail: "Each attempt of its runs and its results, as the ledger keeps them"},
		tui.Choice{ID: "notes", Title: "Notepad", Detail: "Notes the job keeps across its runs"},
		tui.Choice{ID: "remove", Title: "Remove", Detail: "The job, its runs and its notepad", Group: "Danger"})
	if job.GetRunning() {
		choices = slices.Insert(choices, 1, tui.Choice{ID: "cancel", Title: "Stop", Detail: "Stop the run going on now"})
	}
	return j.kit.PickFrom(j.hub, job.GetTitle(), []string{job.GetSchedule() + " · " + j.places.Said(job.GetDeliver())}, "Open", choices, "",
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

// Calls the service about a job, saying what goes on meanwhile, then says what came of it and reads the list again
func (j *jobs) call(busy string, call func() (*cronv1.JobResponse, error)) tea.Cmd {
	j.hub.Busy(busy)
	return tui.Call(j.hub, call, func(response *cronv1.JobResponse) tea.Cmd {
		return tea.Batch(j.hub.Done(response.GetJob().GetTitle()+": "+response.GetMessage()), j.load(nil))
	})
}

// Sends what a form asks through the call, the form taking no second send until the answer comes: a failure is said along the bottom with
// the form kept as it was typed, else then runs with the answer
func send[R any](hub *cards.Hub, form *cards.Form, call func() (R, error), then func(result R) tea.Cmd) tea.Cmd {
	form.SetBusy(true)
	return tui.Async(func() func() tea.Cmd {
		result, err := call()
		return func() tea.Cmd {
			form.SetBusy(false)
			if err != nil {
				return hub.Fail(tui.Reason(err))
			}
			return then(result)
		}
	})
}

func (j *jobs) run(job *cronv1.Job, context string) tea.Cmd {
	return j.call("Starting "+job.GetTitle()+"...", func() (*cronv1.JobResponse, error) {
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

// Removes the job after the question asked along the bottom of the list
func (j *jobs) remove(job *cronv1.Job) tea.Cmd {
	j.list.Confirm(cards.Question{Text: "Remove " + job.GetTitle() + "? Its runs and notepad go with it.", Verb: "Remove", Deletes: true},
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

// Length of time a field holds, such as 10m, as seconds; zero for an empty one, false for text that is no length
func lengthOf(text string) (int64, bool) {
	if text = strings.TrimSpace(text); text == "" {
		return 0, true
	}
	length, ok := runner.Interval(text)
	return int64(length / time.Second), ok
}

// A length of seconds as a field shows it, such as 10 minutes, empty for none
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
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Runs use no tool at all."}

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
			others = append(others, cards.Choice{Value: other.GetId(), Label: other.GetTitle()})
		}
	}
	repeat := ""
	if job.GetRepeatTimes() > 0 {
		repeat = strconv.Itoa(int(job.GetRepeatTimes()))
	}
	said := func(value string) string { return j.places.Said(value) }
	fields := []cards.Field{
		{ID: "name", Label: "Name", Value: job.GetName()},
		{ID: "prompt", Label: "Prompt", Value: job.GetPrompt(), Required: creating && len(job.GetSkills()) == 0,
			Help: "Each run starts fresh, so say everything it needs."},
		{ID: "schedule", Label: "Schedule", Value: job.GetSchedule(), Required: true},
		{ID: "deliver", Label: "Deliver", Kind: cards.FieldChoice, Value: job.GetDeliver(), Picked: true, Says: said},
		{ID: "skills", Label: "Skills", Kind: cards.FieldList, Value: cards.ItemsValue(job.GetSkills()), Choices: skills, Adding: "Add a skill"},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Value: cards.ItemsValue(job.GetWritable()), Path: cards.PathFolder,
			Adding: "Add a folder", Help: "Folders runs may write to."},
		{ID: "continuity", Label: "Continuity", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetContinuity()),
			Help: "Each run sees the job's own last result, so it leaves out what it reported already."},
		{ID: "attach", Label: "One session", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetAttach()),
			Help: "Every run goes on in one session, which sees the runs before and which you can open and answer."},
		{ID: "repeat_times", Label: "Runs", Kind: cards.FieldNumber, Value: repeat, More: true},
		{ID: "failure_deliver", Label: "Failures to", Kind: cards.FieldChoice, Value: job.GetFailureDeliver(), Picked: true, More: true,
			Says: said},
		{ID: "model", Label: "Model", Value: job.GetModel(), More: true},
		{ID: "provider", Label: "Provider", Value: job.GetProvider(), More: true},
		{ID: "pinned", Label: "Pinned", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetPinned()), More: true,
			Help: "Hold it to the main model as it is now, so a later change of the main model leaves it be. It never falls back to " +
				"other models."},
		{ID: "effort", Label: "Effort", Value: job.GetEffort(), More: true},
		{ID: "speed", Label: "Speed", Kind: cards.FieldChoice, Value: job.GetSpeed(), Choices: speeds, Unset: true, More: true,
			Help: "Slow is cheaper, for a job that can wait."},
		{ID: "limit", Label: "Limit", Value: lengthText(job.GetLimit()), More: true,
			Help: "Longest a run may take before it is stopped."},
		{ID: "workdir", Label: "Folder", Value: job.GetWorkdir(), Path: cards.PathFolder, More: true},
		{ID: "toolsets", Label: "Toolsets", Kind: cards.FieldList, Value: held, Choices: append([]cards.Choice{noToolsets}, toolsets...),
			More: true, Adding: "Add a toolset", Help: "The only toolsets runs may use."},
		{ID: "script", Label: "Script", Value: job.GetScript(), More: true,
			Help: "A script of the profile's scripts folder that runs first. The agent is given its output."},
		{ID: "interpreter", Label: "Interpreter", Value: job.GetInterpreter(), More: true},
		{ID: "no_agent", Label: "Agentless", Kind: cards.FieldBool, Value: strconv.FormatBool(job.GetNoAgent()), More: true,
			Help: "No model. The script's output is the result, and nothing is sent when it is empty."},
		{ID: "monitor", Label: "Monitor", Value: job.GetMonitor(), More: true,
			Help: "A run goes only when what it gives changed since the last run."},
		{ID: "context_from", Label: "Reads", Kind: cards.FieldList, Value: cards.ItemsValue(job.GetContextFrom()), Choices: others, More: true,
			Adding: "Add a job", Help: "Jobs whose last result each run is given."},
		{ID: "catch_up", Label: "Catchup", Kind: cards.FieldChoice, Value: job.GetCatchUp(), Choices: catchUps, Unset: true, More: true,
			Help: "What happens to the runs missed while icebath was off."},
		{ID: "grace", Label: "Grace", Value: lengthText(job.GetGrace()), More: true,
			Help: "How late a run may still start before it is skipped to the next."},
		{ID: "timezone", Label: "Zone", Value: job.GetTimezone(), More: true},
	}
	if creating {
		fields = append(fields, cards.Field{ID: "paused", Label: "Start paused", Kind: cards.FieldBool, Value: "false", More: true,
			Help: "Make it without scheduling it, to resume once you looked at it."})
	}
	title := "Edit " + job.GetTitle()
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
			// What the form says now takes the place of a preview still being read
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

// The changes the form makes of the job: every field that differs from what it opened with, and every field filled in for a new job; or
// what is wrong with a value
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
			// A new job is pinned only when asked; unpinning is a change of one that is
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
	return ", next " + render.Relative(timeOf(job.GetNextRun())) + "."
}

// Says along the bottom what the schedule as typed in the form means and its next three runs (schedules.go), or why it can't be read in
// words that name the field, beside a spinner while it is read. The
// answer to a preview asked before another, or before the form was sent or left, is dropped, and so is one that comes while another view
// is over the form, which says its own things along the bottom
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
				return j.hub.Fail(tui.Reason(err))
			case previewed.GetProblem() != "":
				return j.hub.Fail(strs.Full(previewed.GetProblem()))
			}
			return j.hub.Say(previewWords(previewed), cards.NoteInfo)
		}
	})
}

// Drops the answer of a preview still being read, and what the note along the bottom says of it
func (j *jobs) unpreview() {
	j.previewed++
	if j.previewing {
		j.previewing = false
		j.hub.Quiet()
	}
}

// The kept runs of a job, each opened to read what it was given and answered
func (j *jobs) runs(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading the runs of " + job.GetTitle() + "...")
	return tui.Call(j.hub, func() (*cronv1.OutputsResponse, error) {
		return j.service.Outputs(j.kit.Env.Ctx, &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()})
	}, func(listed *cronv1.OutputsResponse) tea.Cmd {
		j.hub.Quiet()
		outputs := listed.GetOutputs()
		if len(outputs) == 0 {
			return j.hub.Done(job.GetTitle() + " has no kept runs yet.")
		}
		choices := make([]tui.Choice, len(outputs))
		for i, out := range outputs {
			choices[i] = tui.Choice{ID: out.GetPath(), Title: render.Relative(out.GetAt().AsTime()), Detail: strs.Size(float64(out.GetSize()))}
		}
		return j.kit.PickFrom(j.hub, "Runs of "+job.GetTitle(), nil, "Read", choices, "", func(choice tui.Choice) tea.Cmd {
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

// Page of a kept run, its markdown drawn again only when the width it is read at or the look changes
func (j *jobs) output(title, text string) *cards.Page {
	width := 0
	var look theme.ID
	var drawn []string
	return cards.NewPage(j.kit.Env, cards.PageSpec{Title: title, Key: "cron.output", Lines: func(w int) []string {
		if w = max(w, 20); w != width || look != j.kit.Env.Theme.ID() || drawn == nil {
			width, look = w, j.kit.Env.Theme.ID()
			drawn = strings.Split(strings.Trim(j.markdown.Render(text, w, j.kit.Env.Theme), "\n"), "\n")
		}
		return drawn
	}})
}

// The notes of a job: each changed or removed, and new ones added
func (j *jobs) notes(job *cronv1.Job) tea.Cmd {
	j.hub.Busy("Reading the notepad...")
	return tui.Call(j.hub, func() (*cronv1.NotesResponse, error) {
		return j.service.Notes(j.kit.Env.Ctx, &cronv1.JobRequest{Profile: j.profile, Id: job.GetId()})
	}, func(read *cronv1.NotesResponse) tea.Cmd {
		j.hub.Quiet()
		notes := read.GetNotes()
		choices := []tui.Choice{{ID: "", Title: "Add", Detail: "A key and its value the job's runs read"}}
		for _, key := range slices.Sorted(maps.Keys(notes)) {
			choices = append(choices, tui.Choice{ID: key, Title: key, Detail: strs.Clip(notes[key], 80), Group: "Notes"})
		}
		return j.kit.PickFrom(j.hub, "Notepad of "+job.GetTitle(), []string{"Runs read these and change them with the cronjob tool."}, "Open",
			choices, "", func(choice tui.Choice) tea.Cmd {
				form := cards.NewForm(j.kit.Env, cards.FormSpec{
					Title: map[bool]string{true: "New note", false: "Note " + choice.ID}[choice.ID == ""],
					Fields: []cards.Field{
						{ID: "key", Label: "Key", Value: choice.ID, Required: true},
						{ID: "value", Label: "Value", Value: notes[choice.ID]},
					},
					Submit: "Save",
					Done: func(f *cards.Form, values map[string]string) tea.Cmd {
						j.hub.Busy("Saving...")
						return send(j.hub, f, func() (*cronv1.NotesResponse, error) {
							// A note given another key is kept under it before the old key goes, so a refused key loses nothing
							saved, err := j.service.Note(j.kit.Env.Ctx, &cronv1.NoteRequest{Profile: j.profile, Id: job.GetId(), Key: values["key"],
								Value: values["value"]})
							if err != nil || choice.ID == "" || strings.TrimSpace(values["key"]) == choice.ID {
								return saved, err
							}
							return j.service.Note(j.kit.Env.Ctx, &cronv1.NoteRequest{Profile: j.profile, Id: job.GetId(), Key: choice.ID})
						}, func(*cronv1.NotesResponse) tea.Cmd {
							return tea.Batch(j.hub.PopTo(j.list), j.hub.Done("Notepad saved."))
						})
					},
				})
				return j.hub.Push(form)
			})
	})
}

// Blueprints to start from, each filled in with a form of its slots
func (j *jobs) blueprints() tea.Cmd {
	j.hub.Busy("Reading the blueprints...")
	return tui.Call(j.hub, func() (*cronv1.BlueprintsResponse, error) {
		return j.service.Blueprints(j.kit.Env.Ctx, &cronv1.BlueprintsRequest{Profile: j.profile})
	}, func(listed *cronv1.BlueprintsResponse) tea.Cmd {
		j.hub.Quiet()
		byKey := map[string]*cronv1.Blueprint{}
		var choices []tui.Choice
		for _, b := range listed.GetBlueprints() {
			byKey[b.GetKey()] = b
			detail := b.GetDescription()
			if b.GetPlugin() != "" {
				detail = strings.TrimSpace(detail + " From " + b.GetPlugin() + ".")
			}
			choices = append(choices, tui.Choice{ID: b.GetKey(), Title: b.GetTitle(), Detail: detail, Group: strs.Capital(b.GetCategory())})
		}
		return j.kit.PickFrom(j.hub, "Blueprints", []string{"Fill one in to schedule it."}, "Fill in", choices, "", func(choice tui.Choice) tea.Cmd {
			return j.fill(byKey[choice.ID])
		})
	})
}

func (j *jobs) fill(b *cronv1.Blueprint) tea.Cmd {
	fields := []cards.Field{{ID: "_name", Label: "Name", Value: b.GetTitle()}}
	for _, slot := range b.GetSlots() {
		field := cards.Field{ID: slot.GetName(), Label: slot.GetLabel(), Value: slot.GetDefault(), Help: slot.GetHelp(), Required: !slot.GetOptional()}
		switch options := slot.GetOptions(); {
		case len(options) > 0 && slot.GetStrict():
			// Only the options are taken, so they are picked from
			field.Kind, field.Unset = cards.FieldChoice, slot.GetOptional()
			for _, option := range options {
				field.Choices = append(field.Choices, cards.Choice{Value: option, Label: strs.Capital(option)})
			}
		}
		fields = append(fields, field)
	}
	said := func(value string) string { return j.places.Said(value) }
	fields = append(fields, cards.Field{ID: "_deliver", Label: "Deliver", Kind: cards.FieldChoice, Value: cmp.Or(b.GetDeliver(), runner.FromOrigin),
		Picked: true, Says: said})
	form := cards.NewForm(j.kit.Env, cards.FormSpec{
		Title:  b.GetTitle(),
		Intro:  []string{b.GetDescription()},
		Fields: fields,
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

// Takes or dismisses a suggestion
func (j *jobs) suggestion(g *cronv1.Suggestion) tea.Cmd {
	intro := []string{g.GetDescription(), "Runs " + g.GetSchedule() + ".", strs.Clip(g.GetPrompt(), 300)}
	return j.kit.PickFrom(j.hub, g.GetTitle(), intro, "Choose", []tui.Choice{
		{ID: "accept", Title: "Schedule", Detail: "Make the job, and edit it after as you like"},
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
