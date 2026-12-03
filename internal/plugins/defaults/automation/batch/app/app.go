// The screen of batches: every batch of the profile with how far it got, starting one over a dataset, following one row by row with the
// statistics of its tools and its log, stopping and continuing one, removing one, opening the session of a row, and the toolset
// distributions a batch samples from
package app

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/app/known"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/runner"
	batchv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/batch/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/batch/v1/batchv1connect"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/tools/v1/toolsv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the batches
const Screen = "batches"

const batchContext = "batches"

// How often the batches are read again while the screen is shown
const refresh = 2 * time.Second

// What the argument of the screen opens over the list
const argStart = "start"

// Words of the choice of how fast the provider serves the rows of a batch
var speeds = []cards.Choice{{Value: "normal", Label: "Normal"}, {Value: "slow", Label: "Slow"}, {Value: "fast", Label: "Fast"},
	{Value: "ultrafast", Label: "Ultrafast"}}

var batchKeys = []keys.Action{
	{ID: "batches.stop", Context: batchContext, Label: "stop", Doc: "Stop the batch in hand, or go on with it", Default: []string{"s"}},
	{ID: "batches.stats", Context: batchContext, Label: "statistics", Doc: "Show the statistics of the batch in hand", Default: []string{"i"}},
	{ID: "batches.log", Context: batchContext, Label: "log", Doc: "Show the log of the batch in hand", Default: []string{"l"}},
	{ID: "batches.distributions", Context: batchContext, Label: "distributions", Doc: "Show the toolset distributions a batch samples from",
		Default: []string{"d"}},
}

type screens struct{}

func Register(registry *app.Registry) {
	registry.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service, tools := batchv1connect.NewBatchServiceClient(conn), toolsv1connect.NewToolServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupAutomation,
		Order:   60,
		Title:   "Batches",
		Short:   "The agent run over a dataset of prompts, each row a run of its own",
		Slash:   []string{"batches"},
		Usage:   "[@profile] [start|<name>]",
		Actions: batchKeys,
		Where:   map[string]string{batchContext: "batches"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, tools: tools, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// The batches of one profile, read again while they are shown
type page struct {
	kit     *tui.Kit
	service batchv1connect.BatchServiceClient
	// tools reads the toolsets a batch may be held to
	tools toolsv1connect.ToolServiceClient
	// Profile the screen was opened on, the one in use when empty
	profile string
	hub     *cards.Hub
	list    *cards.List
	// What was last read: the batches, the distributions and what a new batch takes
	listed  *batchv1.ListResponse
	batches []*batchv1.Batch
	loaded  bool
	err     error
	// Count of the reads asked and the newest one shown, so a read that answers after a later one is dropped
	asked, heard int
	// Count of the times the batches read changed, and the rows of the list as last made of them
	gen      int
	table    table
	watching bool
	reading  bool
}

// Rows of a list as last made and what they were made from: the generation of what they show and the look. Rows that tell how long ago
// something was are made again once a second, those that read as before handed back as they were so the list finds nothing changed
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
	if same && slices.EqualFunc(rows, t.rows, func(a, b []string) bool { return slices.Equal(a, b) }) {
		t.at = now
		return t.rows
	}
	t.ok, t.gen, t.look, t.at, t.rows = true, gen, look, now, rows
	return rows
}

func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Batches",
		Glyph:   t.Glyphs.Jobs,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{batchContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		Rows: func() [][]string {
			return p.table.of(p.gen, p.kit.Env.Theme.ID(), true, func() [][]string {
				rows := make([][]string, len(p.batches))
				for i, b := range p.batches {
					rows[i] = p.cells(b)
				}
				return rows
			})
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.batches) {
				return nil
			}
			return detail(p.batches[i], p.kit.Env.Theme)
		},
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No batches yet. Start one over a dataset with a, or with /batch start <dataset> in a session.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free:    map[string]bool{"hub.add": true, "hub.refresh": true, "batches.distributions": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			start := wm.Hint{Action: "hub.add", Label: "start"}
			if i < 0 || i >= len(p.batches) {
				return []wm.Hint{start, {Action: "batches.distributions", Label: "distributions"}}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "rows"}}
			if label := toggled(p.batches[i]); label != "" {
				hints = append(hints, wm.Hint{Action: "batches.stop", Label: label})
			}
			return append(hints, wm.Hint{Action: "batches.stats", Label: "statistics"}, wm.Hint{Action: "batches.log", Label: "log"},
				wm.Hint{Action: "hub.remove", Label: "remove"}, start)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use":               func(_ *cards.List, i int) tea.Cmd { return p.sheet(p.batches[i].GetOptions().GetName()) },
			"hub.add":               func(*cards.List, int) tea.Cmd { return p.start() },
			"batches.stop":          func(_ *cards.List, i int) tea.Cmd { return p.toggle(p.batches[i]) },
			"batches.stats":         func(_ *cards.List, i int) tea.Cmd { return p.stats(p.batches[i].GetOptions().GetName()) },
			"batches.log":           func(_ *cards.List, i int) tea.Cmd { return p.log(p.batches[i].GetOptions().GetName()) },
			"batches.distributions": func(*cards.List, int) tea.Cmd { return p.distributions() },
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				name := p.batches[i].GetOptions().GetName()
				l.Confirm(cards.Question{Text: "Remove the batch " + name + "? Its files and the sessions of its rows go with it.",
					Verb: "Remove", Deletes: true}, func() tea.Cmd { return p.remove(name) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the batches...")
				p.reading = true
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading the batches...")
	p.reading = true
	var then func() tea.Cmd
	switch {
	case argument == argStart:
		then = p.start
	case argument != "":
		then = func() tea.Cmd { return p.sheet(argument) }
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// What a person calls the state of a batch, in the colour of what it means
func stateWords(state string, t theme.Theme) string {
	switch state {
	case "running":
		return render.Cool(t.Glyphs.Live+" Going on", t)
	case "done":
		return render.Good(t.Glyphs.Done+" Done", t)
	case "stopped":
		return render.Dim(t.Glyphs.Hollow+" Stopped", t)
	case "cut":
		return render.Warm(t.Glyphs.Warn+" Cut short", t)
	case "failed":
		return render.Bad(t.Glyphs.Fail+" Failed", t)
	}
	return render.Dim(strs.Capital(state), t)
}

// Cells of a batch: its name, how far it got, and how it stands
func (p *page) cells(b *batchv1.Batch) []string {
	t := p.kit.Env.Theme
	done := b.GetDone() + b.GetSkipped()
	progress := fmt.Sprintf("%d of %d rows", done, b.GetTotal())
	if b.GetFailed() > 0 {
		progress += fmt.Sprintf(" · %d failed", b.GetFailed())
	}
	if b.GetRunning() > 0 {
		progress += fmt.Sprintf(" · %d running", b.GetRunning())
	}
	return []string{b.GetOptions().GetName(), render.Dim(progress, t), stateWords(b.GetState(), t)}
}

// Time of a stamp, zero for none
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// Money in dollars as a person reads it
func cost(dollars float64) string {
	if dollars == 0 {
		return "no cost known"
	}
	return fmt.Sprintf("$%.4f", dollars)
}

// Tokens of a usage in a line
func tokens(u *batchv1.Usage) string {
	return fmt.Sprintf("%s in, %s out, %s, %s", strs.Thousands(u.GetInput()), strs.Thousands(u.GetOutput()),
		strs.Count(int(u.GetApiCalls()), "model call"), cost(u.GetCost()))
}

// Lines under the list about a batch
func detail(b *batchv1.Batch, t theme.Theme) []string {
	o := b.GetOptions()
	facts := []string{"started " + render.Relative(timeOf(b.GetStarted()))}
	if ended := timeOf(b.GetEnded()); !ended.IsZero() {
		facts = append(facts, "ended "+render.Relative(ended))
	}
	if b.GetBatches() > 0 {
		facts = append(facts, fmt.Sprintf("%d of %d batches", b.GetBatchesDone(), b.GetBatches()))
	}
	lines := []string{render.Dim(strings.Join(facts, " · "), t), "Dataset: " + o.GetDataset()}
	how := "Toolsets from the distribution " + o.GetDistribution()
	if o.GetRestricted() {
		how = "Toolsets " + cmp.Or(strings.Join(o.GetToolsets(), ", "), "none")
	}
	lines = append(lines, how+fmt.Sprintf(", %d workers of %d rows each.", o.GetWorkers(), o.GetBatchSize()))
	if b.GetDiscarded() > 0 {
		lines = append(lines, fmt.Sprintf("%d discarded for holding no reasoning.", b.GetDiscarded()))
	}
	lines = append(lines, "Tokens: "+tokens(b.GetUsage()))
	if b.GetTrajectories() != "" {
		lines = append(lines, render.Dim("Trajectories: "+b.GetTrajectories(), t))
	}
	switch {
	case b.GetCompressed() != "":
		lines = append(lines, render.Dim("Compressed: "+b.GetCompressed(), t))
	case b.GetCompression() != "":
		lines = append(lines, render.Dim("Its trajectories are compressed as "+b.GetCompression()+", on the Trajectories screen.", t))
	}
	if b.GetReason() != "" {
		lines = append(lines, render.Warm(strs.Full(b.GetReason()), t))
	}
	return lines
}

// Reads the batches again, then runs then. A read that answers after one asked later is dropped, and one that answers the batches the list
// holds changes nothing
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	before := p.listed
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		listed, err := p.service.List(p.kit.Env.Ctx, &batchv1.ListRequest{Profile: p.profile})
		same := err == nil && before != nil && proto.Equal(listed, before)
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard {
				p.heard = at
				if p.reading {
					p.reading = false
					p.hub.Quiet()
					if err != nil && len(p.batches) > 0 {
						cmds = append(cmds, p.hub.Fail(tui.Reason(err)))
					}
				}
				changed := err != nil || p.err != nil || !same || p.listed != before
				p.loaded, p.err = true, err
				if err == nil && changed {
					p.listed, p.batches = listed, listed.GetBatches()
					p.gen++
				}
				if changed {
					p.list.Refresh()
				}
			}
			if then != nil {
				cmds = append(cmds, then())
			}
			return tea.Batch(cmds...)
		}
	})
}

// Reads the batches again every little while, while the list is in view; the tick alone ends the chain and lets the flag go
func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.Behind(func() func() tea.Cmd {
		time.Sleep(refresh)
		return func() tea.Cmd {
			switch {
			case !p.hub.Shown():
				p.watching = false
				return nil
			case p.hub.Waiting():
				return p.tick()
			}
			return tea.Batch(p.load(nil), p.tick())
		}
	})
}

// What the key that stops or continues does to the batch: stop one going on, continue one that stopped, failed, was cut short or ended with
// rows that failed, which run again; nothing for one done whole
func toggled(b *batchv1.Batch) string {
	switch {
	case b.GetState() == "running":
		return "stop"
	case b.GetState() == "done" && b.GetFailed() == 0:
		return ""
	}
	return "continue"
}

// Stops a batch going on, or goes on with one that stopped, failed, was cut short or ended with rows that failed
func (p *page) toggle(b *batchv1.Batch) tea.Cmd {
	name := b.GetOptions().GetName()
	request := &batchv1.NameRequest{Profile: p.profile, Name: name}
	switch toggled(b) {
	case "":
		return p.hub.Done("The batch " + name + " is done. Remove it, or start another.")
	case "stop":
		p.hub.Busy("Stopping " + name + "...")
		return tui.Call(p.hub, func() (*batchv1.ChangeResponse, error) {
			return p.service.Stop(p.kit.Env.Ctx, request)
		}, func(changed *batchv1.ChangeResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
		})
	}
	p.hub.Busy("Going on with " + name + "...")
	return tui.Call(p.hub, func() (*batchv1.BatchResponse, error) {
		return p.service.Continue(p.kit.Env.Ctx, request)
	}, func(*batchv1.BatchResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Going on with the batch "+name+". Its rows done are not run again."), p.load(nil))
	})
}

// Removes a batch, its files and the sessions of its rows
func (p *page) remove(name string) tea.Cmd {
	p.hub.Busy("Removing " + name + "...")
	return tui.Call(p.hub, func() (*batchv1.ChangeResponse, error) {
		return p.service.Remove(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
	}, func(changed *batchv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// Text of a number of a form, empty for none
func number(n int32) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(int(n))
}

// Whole number a field holds, zero for none; false for text that is no whole number
func whole(text string) (int32, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, true
	}
	n, err := strconv.Atoi(text)
	return int32(n), err == nil && n >= 0
}

// noToolsets is the choice that holds every row to no toolset at all.
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Every row runs with no tool at all."}

// start opens a new batch's form, filled from the settings.
// The profile's toolsets are read off the UI loop first.
func (p *page) start() tea.Cmd {
	p.hub.Busy("Reading the toolsets...")
	return tui.Async(func() func() tea.Cmd {
		toolsets := known.Toolsets(p.kit.Env.Ctx, p.tools, p.profile)
		return func() tea.Cmd {
			p.hub.Quiet()
			return p.startForm(toolsets)
		}
	})
}

// startForm is the form of a new batch, the toolsets a batch may be held to among its choices.
func (p *page) startForm(toolsets []cards.Choice) tea.Cmd {
	defaults := p.listed.GetDefaults()
	var choices []cards.Choice
	for _, d := range p.listed.GetDistributions() {
		choices = append(choices, cards.Choice{Value: d.GetName(), Label: d.GetName(), Meaning: strs.Clip(d.GetDescription(), 70)})
	}
	var efforts []cards.Choice
	for _, effort := range provider.Ladder {
		efforts = append(efforts, cards.Choice{Value: effort, Label: provider.EffortTitle(effort)})
	}
	limit := ""
	if seconds := defaults.GetRowTimeout(); seconds > 0 {
		limit = strs.Span(time.Duration(seconds) * time.Second)
	}
	fields := []cards.Field{
		{ID: "dataset", Label: "Dataset", Required: true, Path: cards.PathFile,
			Help: "A JSONL file whose every line is an object with a prompt, and may name an image, a folder, a system prompt and toolsets."},
		{ID: "name", Label: "Name", Help: "The batch's name and the name of its folder."},
		{ID: "distribution", Label: "Toolsets", Kind: cards.FieldChoice, Value: defaults.GetDistribution(), Choices: choices,
			Help: "The distribution each row's toolsets are sampled from."},
		{ID: "size", Label: "Batch size", Kind: cards.FieldNumber, Value: number(defaults.GetBatchSize()),
			Help: "Rows one worker runs in turn."},
		{ID: "workers", Label: "Workers", Kind: cards.FieldNumber, Value: number(defaults.GetWorkers()), Help: "Batches of rows run at once."},
		{ID: "reasoning", Label: "Reasoning", Kind: cards.FieldBool, Value: strconv.FormatBool(defaults.GetRequireReasoning()),
			Help: "Discard a row none of whose replies holds reasoning."},
		{ID: "compress", Label: "Compress", Kind: cards.FieldBool, Value: strconv.FormatBool(defaults.GetCompress()),
			Help: "Shrink the trajectories to the token budget of Trajectories once the batch ends."},
		{ID: "model", Label: "Model", More: true, Help: "The model every row runs on."},
		{ID: "provider", Label: "Provider", More: true, Help: "The provider of that model."},
		{ID: "effort", Label: "Effort", Kind: cards.FieldChoice, Choices: efforts, Unset: true, More: true, Help: "How much the model thinks."},
		{ID: "speed", Label: "Speed", Kind: cards.FieldChoice, Value: cmp.Or(defaults.GetSpeed(), "normal"), Choices: speeds, More: true,
			Help: "How fast the provider serves the rows. Slow is cheaper, for a batch that can wait."},
		{ID: "turns", Label: "Model calls", Kind: cards.FieldNumber, Value: number(defaults.GetMaxTurns()), More: true,
			Help: "The most model calls of a row."},
		{ID: "toolsets", Label: "Only toolsets", Kind: cards.FieldList, Choices: append([]cards.Choice{noToolsets}, toolsets...), More: true,
			Adding: "Add a toolset", Help: "Toolsets every row is held to, the distribution unused."},
		{ID: "instructions", Label: "Instructions", More: true,
			Help: "What the agent is told on top of what every session is told. It is kept out of the trajectories."},
		{ID: "prefill", Label: "Examples", Path: cards.PathFile, More: true,
			Help: "A JSON file of messages every model call sends before a row's own, a list of role and content."},
		{ID: "samples", Label: "Rows", Kind: cards.FieldNumber, More: true, Help: "Run the first rows alone."},
		{ID: "limit", Label: "Time limit", Value: limit, More: true, Help: "The longest a row may take."},
		{ID: "retries", Label: "Retries", Kind: cards.FieldNumber, Value: number(defaults.GetRetries()), More: true,
			Help: "How often a row that failed is tried again before the batch goes on."},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Path: cards.PathFolder, More: true, Adding: "Add a folder",
			Help: "Folders the rows may write to."},
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "New batch",
		Intro:  []string{"Each row of the dataset runs as a session of its own, and its trajectory is kept."},
		Fields: fields,
		Submit: "Start",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			o := &batchv1.Options{Name: strings.TrimSpace(values["name"]), Dataset: strings.TrimSpace(values["dataset"]),
				Distribution: values["distribution"], Model: strings.TrimSpace(values["model"]), Provider: strings.TrimSpace(values["provider"]),
				Effort: values["effort"], Instructions: strings.TrimSpace(values["instructions"]), Prefill: strings.TrimSpace(values["prefill"]),
				RequireReasoning: values["reasoning"] == "true", Compress: values["compress"] == "true", Speed: values["speed"],
				Writable: cards.ItemsOf(values["writable"])}
			for _, field := range []struct {
				id   string
				into *int32
			}{{"size", &o.BatchSize}, {"workers", &o.Workers}, {"turns", &o.MaxTurns}, {"samples", &o.MaxSamples}, {"retries", &o.Retries}} {
				n, ok := whole(values[field.id])
				if !ok {
					return p.hub.Fail("Each number of the batch must be a whole number, or left empty.")
				}
				*field.into = n
			}
			if text := strings.TrimSpace(values["limit"]); text != "" {
				length, ok := runner.Interval(text)
				if !ok {
					return p.hub.Fail(text + " is not a length of time. Write one in s, m or h.")
				}
				o.RowTimeout = int32(length / time.Second)
			}
			// Toolsets picked hold every row to them, and None holds it to no tool at all
			if names := cards.ItemsOf(values["toolsets"]); len(names) > 0 {
				o.Restricted, o.Toolsets = true, []string{}
				if !slices.Contains(names, noToolsets.Value) {
					o.Toolsets = names
				}
			}
			p.hub.Busy("Starting the batch...")
			f.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				started, err := p.service.Start(p.kit.Env.Ctx, &batchv1.StartRequest{Profile: p.profile, Options: o})
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(tui.Reason(err))
					}
					name := started.GetBatch().GetOptions().GetName()
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Started the batch "+name+"."), p.load(func() tea.Cmd { return p.sheet(name) }))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// What a row's state is in words, in the colour of what it means
func rowState(state string, t theme.Theme) string {
	switch state {
	case "running":
		return render.Cool(t.Glyphs.Live+" running", t)
	case "done":
		return render.Good(t.Glyphs.Done+" done", t)
	case "discarded":
		return render.Dim(t.Glyphs.Skip+" discarded", t)
	case "failed":
		return render.Bad(t.Glyphs.Fail+" failed", t)
	case "stopped":
		return render.Dim(t.Glyphs.Hollow+" stopped", t)
	}
	return render.Dim(state, t)
}

// One batch row by row, read again while it is shown: each row with how it came out, its session opened from here
func (p *page) sheet(name string) tea.Cmd {
	var batch *batchv1.Batch
	var rows []*batchv1.Row
	total := 0
	loaded := false
	var failed error
	var list *cards.List
	asked, heard, gen := 0, 0, 0
	var made table
	read := func() tea.Cmd {
		asked++
		at := asked
		return tui.AsyncTo(p.hub, func() func() tea.Cmd {
			got, err := p.service.Get(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
			var listed *batchv1.RowsResponse
			if err == nil {
				listed, err = p.service.Rows(p.kit.Env.Ctx, &batchv1.RowsRequest{Profile: p.profile, Name: name, Limit: 5000})
			}
			return func() tea.Cmd {
				if at <= heard {
					return nil
				}
				heard = at
				loaded, failed = true, err
				if err == nil {
					batch, rows, total = got.GetBatch(), listed.GetRows(), int(listed.GetTotal())
					gen++
				}
				list.Refresh()
				if err != nil && len(rows) > 0 {
					return p.hub.Fail(tui.Reason(err))
				}
				return nil
			}
		})
	}
	var follow func() tea.Cmd
	follow = func() tea.Cmd {
		return tui.Behind(func() func() tea.Cmd {
			time.Sleep(refresh)
			return func() tea.Cmd {
				if !p.hub.Shown() || !p.hub.Holds(list) {
					return nil
				}
				return tea.Batch(read(), follow())
			}
		})
	}
	t := p.kit.Env.Theme
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Batch " + name,
		Glyph:   t.Glyphs.Jobs,
		Key:     "batches.rows",
		Context: cards.HubContext,
		Shared:  []string{batchContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}, {}},
		Banner: func() string {
			if batch == nil {
				return ""
			}
			banner := strings.Join(p.cells(batch)[1:], "  ")
			if total > len(rows) {
				banner += render.Dim(fmt.Sprintf("  · the first %d of %d rows shown", len(rows), total), p.kit.Env.Theme)
			}
			return banner
		},
		Rows: func() [][]string {
			return made.of(gen, p.kit.Env.Theme.ID(), false, func() [][]string {
				look := p.kit.Env.Theme
				out := make([][]string, len(rows))
				for i, row := range rows {
					out[i] = []string{"#" + strconv.Itoa(int(row.GetIndex())), rowState(row.GetState(), look), strs.Clip(row.GetPrompt(), 60),
						render.Dim(strs.Thousands(row.GetUsage().GetInput()+row.GetUsage().GetOutput())+" tokens", look)}
				}
				return out
			})
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			row, look := rows[i], p.kit.Env.Theme
			facts := []string{strs.Count(int(row.GetAttempts()), "attempt"), strs.Count(int(row.GetToolCalls()), "tool call")}
			if started := timeOf(row.GetStarted()); !started.IsZero() {
				facts = append(facts, "started "+render.Relative(started))
			}
			lines := []string{render.Dim(strings.Join(facts, " · "), look)}
			if len(row.GetToolsets()) > 0 {
				lines = append(lines, "Toolsets: "+strings.Join(row.GetToolsets(), ", "))
			}
			lines = append(lines, "Tokens: "+tokens(row.GetUsage()))
			if row.GetPartial() {
				lines = append(lines, render.Warm("It used every model call it may make.", look))
			}
			if row.GetError() != "" {
				lines = append(lines, render.Warm(row.GetError(), look))
			}
			if row.GetSession() != "" {
				lines = append(lines, render.Dim("Its session opens with enter.", look))
			}
			return append(lines, "", row.GetPrompt())
		},
		Empty: func() string {
			if !loaded {
				return ""
			}
			return tui.Waiting(loaded, failed, "No row has run yet.")
		},
		Free: map[string]bool{"hub.refresh": true, "batches.stop": true, "batches.stats": true, "batches.log": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			var hints []wm.Hint
			if i >= 0 && i < len(rows) && rows[i].GetSession() != "" {
				hints = append(hints, wm.Hint{Action: "hub.use", Label: "session"})
			}
			if label := toggled(batch); batch != nil && label != "" {
				hints = append(hints, wm.Hint{Action: "batches.stop", Label: label})
			}
			return append(hints, wm.Hint{Action: "batches.stats", Label: "statistics"}, wm.Hint{Action: "batches.log", Label: "log"})
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(rows) || rows[i].GetSession() == "" {
					return nil
				}
				return tea.Batch(p.hub.Leave(), p.kit.OpenSession(p.profile, rows[i].GetSession()))
			},
			"batches.stop": func(*cards.List, int) tea.Cmd {
				if batch == nil {
					return nil
				}
				return tea.Batch(p.toggle(batch), read())
			},
			"batches.stats": func(*cards.List, int) tea.Cmd { return p.stats(name) },
			"batches.log":   func(*cards.List, int) tea.Cmd { return p.log(name) },
			"hub.refresh":   func(*cards.List, int) tea.Cmd { return read() },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), read(), follow())
}

// The statistics of a batch: the use of each tool, the reasoning of the replies, how long it took and what it took
func (p *page) stats(name string) tea.Cmd {
	p.hub.Busy("Reading the statistics...")
	return tui.Call(p.hub, func() (*batchv1.GetResponse, error) {
		return p.service.Get(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
	}, func(got *batchv1.GetResponse) tea.Cmd {
		p.hub.Quiet()
		t := p.kit.Env.Theme
		stats := got.GetStatistics()
		var lines []string
		if stats == nil {
			lines = []string{"The batch has no statistics yet. They are written once a run of it ends."}
		} else {
			lines = append(lines, render.Group("Rows", t), fmt.Sprintf("Done %d, discarded %d, failed %d, of %d.", got.GetBatch().GetDone(),
				got.GetBatch().GetDiscarded(), got.GetBatch().GetFailed(), got.GetBatch().GetTotal()),
				"Took "+strs.Span(time.Duration(stats.GetDurationSeconds()*float64(time.Second)).Round(time.Second))+".", "",
				render.Group("Reasoning", t))
			if turns := stats.GetAssistantTurns(); turns > 0 {
				lines = append(lines, fmt.Sprintf("%s of the agent, %d with reasoning and %d without.", strs.Count(int(turns), "reply"),
					stats.GetWithReasoning(), stats.GetWithoutReasoning()))
			} else {
				lines = append(lines, "No reply of the agent was kept.")
			}
			lines = append(lines, "", render.Group("Tools", t))
			if len(stats.GetTools()) == 0 {
				lines = append(lines, "No tool was called.")
			}
			for _, tool := range stats.GetTools() {
				lines = append(lines, fmt.Sprintf("%s  %s, %d succeeded, %d failed, %s%% succeeded", tool.GetName(),
					strs.Count(int(tool.GetCount()), "call"), tool.GetSuccess(), tool.GetFailure(), strs.Number(tool.GetSuccessRate())))
			}
			lines = append(lines, "", render.Group("Tokens", t), tokens(stats.GetUsage()))
		}
		return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Statistics of " + name, Key: "batches.stats",
			Lines: func(w int) []string { return wrapped(lines, w) }}))
	})
}

// The lines wrapped to the width
func wrapped(lines []string, w int) []string {
	var out []string
	for _, line := range lines {
		out = append(out, strings.Split(render.Wrap(line, max(w, 20)), "\n")...)
	}
	return out
}

// The log of a batch, its end followed while it is shown
func (p *page) log(name string) tea.Cmd {
	var lines []string
	var page *cards.Page
	var read func() tea.Cmd
	read = func() tea.Cmd {
		return tui.Behind(func() func() tea.Cmd {
			got, err := p.service.Get(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
			return func() tea.Cmd {
				if err != nil {
					return p.hub.Fail(tui.Reason(err))
				}
				lines = got.GetLog()
				if len(lines) == 0 {
					lines = []string{"The log is empty."}
				}
				if got.GetBatch().GetState() != "running" || !p.hub.Shown() || !p.hub.Holds(page) {
					return nil
				}
				return tui.Behind(func() func() tea.Cmd {
					time.Sleep(refresh)
					return func() tea.Cmd { return read() }
				})
			}
		})
	}
	page = cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Log of " + name, Key: "batches.log", Follow: true,
		Lines: func(w int) []string { return wrapped(lines, w) }})
	return tea.Batch(p.hub.Push(page), read())
}

// The toolset distributions a batch samples from, each with the chances of its toolsets
func (p *page) distributions() tea.Cmd {
	t := p.kit.Env.Theme
	var lines []string
	for _, d := range p.listed.GetDistributions() {
		title := d.GetName()
		if d.GetOwn() {
			title += render.Dim(" · yours", t)
		}
		chances := make([]string, len(d.GetChances()))
		for i, chance := range d.GetChances() {
			chances[i] = fmt.Sprintf("%s %d%%", chance.GetToolsets(), chance.GetPercent())
		}
		lines = append(lines, title, render.Dim(d.GetDescription(), t), strings.Join(chances, ", "), "")
	}
	lines = append(lines, render.Dim("Add your own under Own distributions in the settings of Batches.", t))
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Distributions", Key: "batches.distributions",
		Lines: func(w int) []string { return wrapped(lines, w) }}))
}
