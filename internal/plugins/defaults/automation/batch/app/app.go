// Batches screen: lists profile batches, starts batches on a dataset, tracks rows, statistics, and logs, pauses/resumes or removes batches,
// opens row sessions, and displays toolset distributions.
package app

import (
	"cmp"
	"fmt"
	"math"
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
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen is the batches screen ID.
const Screen = "batches"

const batchContext = "batches"

// Refresh interval while the batches screen is active.
const refresh = 2 * time.Second

// argStart opens the new batch form, and any other argument opens that named batch.
const argStart = "start"

// Processing speed choices for batch rows.
var speeds = []cards.Choice{{Value: "normal", Label: "Normal"}, {Value: "slow", Label: "Slow"}, {Value: "fast", Label: "Fast"},
	{Value: "ultrafast", Label: "Ultrafast"}}

var batchKeys = []keys.Action{
	{ID: "batches.stop", Context: batchContext, Label: "stop", Doc: "Pause or resume the selected batch", Default: []string{"s"}},
	{ID: "batches.stats", Context: batchContext, Label: "statistics", Doc: "Show the selected batch's statistics", Default: []string{"i"}},
	{ID: "batches.log", Context: batchContext, Label: "log", Doc: "Show the selected batch's log", Default: []string{"l"}},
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
		Short:   "Run the agent once per prompt in a dataset",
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

// page displays and refreshes batches for a single profile.
type page struct {
	kit     *tui.Kit
	service batchv1connect.BatchServiceClient
	// tools fetches the toolsets available to restrict a batch.
	tools toolsv1connect.ToolServiceClient
	// Profile selected when the screen opened, or empty when using the active profile.
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Last list response containing batches, distributions, and defaults.
	listed  *batchv1.ListResponse
	batches []*batchv1.Batch
	loaded  bool
	err     error
	// Request sequence numbers to discard stale responses.
	asked, heard int
	// Generation counter and cached table rows.
	gen      int
	table    table
	watching bool
	reading  bool
}

// table caches rendered list rows by generation and theme, refreshing time-relative rows once per second if their text changes.
type table struct {
	ok   bool
	gen  int
	look theme.ID
	at   time.Time
	rows [][]string
}

// of returns cached rows unless generation, theme, or elapsed time requires rebuilding them.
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
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.batches) {
				return nil
			}
			return batchFacts(p.batches[i])
		},
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No batches yet.")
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
				l.Confirm(removing(name), func() tea.Cmd { return p.remove(name) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Loading batches...")
				p.reading = true
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Loading batches...")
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

// stateLabel formats and colors a batch state label.
func stateLabel(state string, t theme.Theme) string {
	switch state {
	case "running":
		return render.Cool(t.Glyphs.Live+" Running", t)
	case "done":
		return render.Good(t.Glyphs.Done+" Done", t)
	case "stopped":
		return render.Dim(t.Glyphs.Hollow+" Stopped", t)
	case "cut":
		return render.Warm(t.Glyphs.Warn+" Interrupted", t)
	case "failed":
		return render.Bad(t.Glyphs.Fail+" Failed", t)
	}
	return render.Dim(strs.Capital(plain(state)), t)
}

// drawable strips terminal escape sequences, control characters, bidi overrides, and hidden TAG characters while keeping line breaks.
func drawable(text string) string {
	return term.StripToolMetadata(term.SanitizeDisplay(text))
}

// plain normalizes text to a single line safe for terminal rendering.
func plain(text string) string {
	return strs.Line(drawable(text))
}

// removing returns the confirmation prompt for deleting a batch.
func removing(name string) cards.Question {
	return cards.Question{Text: "Remove batch " + plain(name) + "? Its files and row sessions will also be deleted.", Verb: "Remove",
		Deletes: true}
}

// cells builds the table columns for a batch: name, progress, and state.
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
	return []string{plain(b.GetOptions().GetName()), render.Dim(progress, t), stateLabel(b.GetState(), t)}
}

// timeOf converts a protobuf timestamp to time.Time, returning zero for nil.
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// cost formats a USD amount, or "no cost known" when zero.
func cost(dollars float64) string {
	if dollars == 0 {
		return "no cost known"
	}
	return fmt.Sprintf("$%.4f", dollars)
}

// tokens formats a one-line summary of token counts, API calls, and cost.
func tokens(u *batchv1.Usage) string {
	return fmt.Sprintf("%s in, %s out, %s, %s", strs.Thousands(u.GetInput()), strs.Thousands(u.GetOutput()),
		strs.Count(int(u.GetApiCalls()), "model call"), cost(u.GetCost()))
}

// detail returns the status lines below the batch list: active compression and stop reason.
func detail(b *batchv1.Batch, t theme.Theme) []string {
	var lines []string
	if b.GetCompressed() == "" && b.GetCompression() != "" {
		lines = append(lines, render.Dim("Compressing trajectories as "+plain(b.GetCompression())+" on the Trajectories screen.", t))
	}
	if b.GetReason() != "" {
		lines = append(lines, render.Warm(strs.Full(drawable(b.GetReason())), t))
	}
	return lines
}

// batchFacts returns labeled metadata fields for a batch.
func batchFacts(b *batchv1.Batch) []render.Fact {
	o := b.GetOptions()
	ended, batches, discarded := "", "", ""
	if at := timeOf(b.GetEnded()); !at.IsZero() {
		ended = strs.Relative(at)
	}
	if b.GetBatches() > 0 {
		batches = fmt.Sprintf("%d of %d", b.GetBatchesDone(), b.GetBatches())
	}
	if b.GetDiscarded() > 0 {
		discarded = strconv.Itoa(int(b.GetDiscarded())) + ", without reasoning"
	}
	toolsets := "From distribution " + plain(o.GetDistribution())
	if o.GetRestricted() {
		toolsets = cmp.Or(plain(strings.Join(o.GetToolsets(), ", ")), "None")
	}
	return []render.Fact{{Label: "Started", Value: strs.Relative(timeOf(b.GetStarted()))}, {Label: "Ended", Value: ended},
		{Label: "Batches", Value: batches}, {Label: "Dataset", Value: plain(o.GetDataset())}, {Label: "Toolsets", Value: toolsets},
		{Label: "Workers", Value: fmt.Sprintf("%d, %d rows each", o.GetWorkers(), o.GetBatchSize())}, {Label: "Discarded", Value: discarded},
		{Label: "Tokens", Value: tokens(b.GetUsage())}, {Label: "Trajectories", Value: plain(b.GetTrajectories())},
		{Label: "Compressed", Value: plain(b.GetCompressed())}}
}

// load fetches the batch list and runs then. Stale or unchanged responses are ignored, and errors show a toast once per user refresh or
// after a healthy read.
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
				asked := p.reading
				if p.reading {
					p.reading = false
					p.hub.Quiet()
				}
				if err != nil && (asked || p.err == nil) {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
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

// watch starts periodic background refreshes while the screen is visible.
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

// toggled returns the stop or continue action label, or empty when completed with no failed rows.
func toggled(b *batchv1.Batch) string {
	switch {
	case b.GetState() == "running":
		return "stop"
	case b.GetState() == "done" && b.GetFailed() == 0:
		return ""
	}
	return "continue"
}

// toggle stops a running batch or resumes a stopped, interrupted, or partially failed batch.
func (p *page) toggle(b *batchv1.Batch) tea.Cmd {
	name := b.GetOptions().GetName()
	request := &batchv1.NameRequest{Profile: p.profile, Name: name}
	switch toggled(b) {
	case "":
		return p.hub.Done("Batch " + name + " is complete. Remove it or start another.")
	case "stop":
		p.hub.Busy("Stopping " + plain(name) + "...")
		return tui.Call(p.hub, func() (*batchv1.ChangeResponse, error) {
			return p.service.Stop(p.kit.Env.Ctx, request)
		}, func(changed *batchv1.ChangeResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
		})
	}
	p.hub.Busy("Resuming " + plain(name) + "...")
	return tui.Call(p.hub, func() (*batchv1.BatchResponse, error) {
		return p.service.Continue(p.kit.Env.Ctx, request)
	}, func(*batchv1.BatchResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Resumed batch "+name+". Completed rows won't run again."), p.load(nil))
	})
}

// remove deletes a batch, its files, and its row sessions.
func (p *page) remove(name string) tea.Cmd {
	p.hub.Busy("Removing " + plain(name) + "...")
	return tui.Call(p.hub, func() (*batchv1.ChangeResponse, error) {
		return p.service.Remove(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
	}, func(changed *batchv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// number formats an int32 for form fields, returning empty for zero.
func number(n int32) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(int(n))
}

// whole parses a non-negative integer from text, returning 0 for empty strings.
func whole(text string) (int32, bool) {
	text = strings.TrimSpace(text)
	if text == "" {
		return 0, true
	}
	n, err := strconv.Atoi(text)
	return int32(n), err == nil && n >= 0
}

// wholeCheck validates that a numeric field is empty or a non-negative integer.
func wholeCheck(text string) string {
	if _, ok := whole(text); !ok {
		return "not a whole number"
	}
	return ""
}

// interval validates that a timeout field is empty or a valid duration.
func interval(text string) string {
	if text = strings.TrimSpace(text); text == "" {
		return ""
	}
	if _, ok := runner.Interval(text); !ok {
		return "not a duration such as 30s, 5m or 2h"
	}
	return ""
}

// noToolsets disables all tools for every row.
var noToolsets = cards.Choice{Value: "none", Label: "None", Meaning: "Run every row without tools."}

// start loads profile toolsets off the UI thread and opens the new batch form.
func (p *page) start() tea.Cmd {
	p.hub.Busy("Loading toolsets...")
	return tui.Async(func() func() tea.Cmd {
		toolsets := known.Toolsets(p.kit.Env.Ctx, p.tools, p.profile)
		return func() tea.Cmd {
			p.hub.Quiet()
			return p.startForm(toolsets)
		}
	})
}

// distributionChoices builds form choices from available toolset distributions.
func distributionChoices(distributions []*batchv1.Distribution) []cards.Choice {
	var choices []cards.Choice
	for _, d := range distributions {
		choices = append(choices, cards.Choice{Value: d.GetName(), Label: plain(d.GetName()), Meaning: drawable(d.GetDescription())})
	}
	return choices
}

// safeChoices sanitizes choice labels and descriptions for display while preserving raw submission values.
func safeChoices(choices []cards.Choice) []cards.Choice {
	out := make([]cards.Choice, len(choices))
	for i, c := range choices {
		out[i] = cards.Choice{Value: c.Value, Label: plain(c.Label), Meaning: drawable(c.Meaning)}
	}
	return out
}

// startForm pushes the new batch configuration form.
func (p *page) startForm(toolsets []cards.Choice) tea.Cmd {
	return p.hub.Push(cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "New batch",
		Fields: p.startFields(toolsets),
		Submit: "Start",
		Done:   p.started,
	}))
}

// startFields constructs the new batch form fields from profile defaults and available toolsets.
func (p *page) startFields(toolsets []cards.Choice) []cards.Field {
	defaults := p.listed.GetDefaults()
	choices := distributionChoices(p.listed.GetDistributions())
	var efforts []cards.Choice
	for _, effort := range provider.Ladder {
		efforts = append(efforts, cards.Choice{Value: effort, Label: provider.EffortTitle(effort)})
	}
	limit := ""
	if seconds := defaults.GetRowTimeout(); seconds > 0 {
		limit = strs.Span(time.Duration(seconds) * time.Second)
	}
	return []cards.Field{
		{ID: "dataset", Label: "Dataset", Required: true, Path: cards.PathFile,
			Help: "A JSONL file. Each line is an object with a prompt and optional image, folder, system prompt and toolsets."},
		{ID: "name", Label: "Name", Help: "Also used as the batch folder name."},
		{ID: "distribution", Label: "Toolsets", Kind: cards.FieldChoice, Value: defaults.GetDistribution(), Choices: choices, Says: plain,
			Help: "The distribution for sampling each row's toolsets."},
		{ID: "size", Label: "Batch size", Kind: cards.FieldNumber, Value: number(defaults.GetBatchSize()),
			Help: "Rows per worker, run in sequence.", Check: wholeCheck},
		{ID: "workers", Label: "Workers", Kind: cards.FieldNumber, Value: number(defaults.GetWorkers()), Help: "Concurrent batches of rows.",
			Check: wholeCheck},
		{ID: "reasoning", Label: "Reasoning", Kind: cards.FieldBool, Value: strconv.FormatBool(defaults.GetRequireReasoning()),
			Help: "Discard rows with replies that contain no reasoning."},
		{ID: "compress", Label: "Compress", Kind: cards.FieldBool, Value: strconv.FormatBool(defaults.GetCompress()),
			Help: "Shrink the trajectories to the Trajectories token budget when the batch ends."},
		{ID: "model", Label: "Model", More: true, Help: "The model every row runs on."},
		{ID: "provider", Label: "Provider", More: true, Help: "The model's provider."},
		{ID: "effort", Label: "Effort", Kind: cards.FieldChoice, Choices: efforts, Unset: true, More: true, Help: "How much the model thinks."},
		{ID: "speed", Label: "Speed", Kind: cards.FieldChoice, Value: cmp.Or(defaults.GetSpeed(), "normal"), Choices: speeds, Says: plain,
			More: true, Help: "Choose Slow for a lower price when supported and the batch can wait."},
		{ID: "turns", Label: "Model calls", Kind: cards.FieldNumber, Value: number(defaults.GetMaxTurns()), More: true,
			Help: "Model call limit per row.", Check: wholeCheck},
		{ID: "toolsets", Label: "Only toolsets", Kind: cards.FieldList, Choices: append([]cards.Choice{noToolsets}, safeChoices(toolsets)...),
			Says: plain, More: true, Adding: "Add a toolset", Help: "Restrict every row to these toolsets and ignore the distribution."},
		{ID: "instructions", Label: "Instructions", More: true,
			Help: "Extra instructions for the agent, excluded from saved trajectories."},
		{ID: "prefill", Label: "Examples", Path: cards.PathFile, More: true,
			Help: "JSON file with example messages (role and content) prepended to each row."},
		{ID: "samples", Label: "Rows", Kind: cards.FieldNumber, More: true, Help: "Run only this many rows from the start.", Check: wholeCheck},
		{ID: "limit", Label: "Time limit", Value: limit, More: true, Help: "Time limit per row.", Check: interval},
		{ID: "retries", Label: "Retries", Kind: cards.FieldNumber, Value: number(defaults.GetRetries()), More: true,
			Help: "Retry limit per failed row.", Check: wholeCheck},
		{ID: "writable", Label: "Writable folders", Kind: cards.FieldList, Path: cards.PathFolder, Says: plain, More: true,
			Adding: "Add a folder", Help: "Folders where rows may write files."},
	}
}

// started submits the new batch form and opens the batch detail view.
func (p *page) started(f *cards.Form, values map[string]string) tea.Cmd {
	o := &batchv1.Options{Name: strings.TrimSpace(values["name"]), Dataset: strings.TrimSpace(values["dataset"]),
		Distribution: values["distribution"], Model: strings.TrimSpace(values["model"]), Provider: strings.TrimSpace(values["provider"]),
		Effort: values["effort"], Instructions: strings.TrimSpace(values["instructions"]), Prefill: strings.TrimSpace(values["prefill"]),
		RequireReasoning: values["reasoning"] == "true", Compress: values["compress"] == "true", Speed: values["speed"],
		Writable: cards.ItemsOf(values["writable"])}
	for _, field := range []struct {
		id   string
		into *int32
	}{{"size", &o.BatchSize}, {"workers", &o.Workers}, {"turns", &o.MaxTurns}, {"samples", &o.MaxSamples}, {"retries", &o.Retries}} {
		// Validation passed, so each value is empty or a non-negative integer.
		*field.into, _ = whole(values[field.id])
	}
	if text := strings.TrimSpace(values["limit"]); text != "" {
		length, _ := runner.Interval(text)
		o.RowTimeout = int32(length / time.Second)
	}
	// Selected toolsets restrict every row; "none" disables all tools.
	if names := cards.ItemsOf(values["toolsets"]); len(names) > 0 {
		o.Restricted, o.Toolsets = true, []string{}
		if !slices.Contains(names, noToolsets.Value) {
			o.Toolsets = names
		}
	}
	p.hub.Busy("Starting batch...")
	f.SetBusy(true)
	return tui.Async(func() func() tea.Cmd {
		started, err := p.service.Start(p.kit.Env.Ctx, &batchv1.StartRequest{Profile: p.profile, Options: o})
		return func() tea.Cmd {
			f.SetBusy(false)
			if err != nil {
				return p.hub.Fail(lang.Reason(err))
			}
			name := started.GetBatch().GetOptions().GetName()
			return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Started batch "+name+"."), p.load(func() tea.Cmd { return p.sheet(name) }))
		}
	})
}

// rowState formats and colors a batch row state label.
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
	return render.Dim(plain(state), t)
}

// rowCells returns the row index, state, and token count (full prompts appear in the detail pane).
func rowCells(row *batchv1.Row, t theme.Theme) []string {
	return []string{"#" + strconv.Itoa(int(row.GetIndex())), rowState(row.GetState(), t),
		render.Dim(strs.Thousands(row.GetUsage().GetInput()+row.GetUsage().GetOutput())+" tokens", t)}
}

// rowDetail returns the warning, error, and sanitized prompt lines for a batch row.
func rowDetail(row *batchv1.Row, t theme.Theme) []string {
	var trouble []string
	if row.GetPartial() {
		trouble = append(trouble, render.Warm("Used all allowed model calls.", t))
	}
	if row.GetError() != "" {
		trouble = append(trouble, render.Warm(drawable(row.GetError()), t))
	}
	return render.Blocks(trouble, strings.Split(render.Untab(drawable(row.GetPrompt())), "\n"))
}

// rowFacts returns labeled metadata fields for a batch row.
func rowFacts(row *batchv1.Row) []render.Fact {
	started := ""
	if at := timeOf(row.GetStarted()); !at.IsZero() {
		started = strs.Relative(at)
	}
	return []render.Fact{{Label: "Attempts", Value: strconv.Itoa(int(row.GetAttempts()))},
		{Label: "Tool calls", Value: strconv.Itoa(int(row.GetToolCalls()))}, {Label: "Started", Value: started},
		{Label: "Toolsets", Value: plain(strings.Join(row.GetToolsets(), ", "))}, {Label: "Tokens", Value: tokens(row.GetUsage())}}
}

// sheet displays and auto-refreshes a batch's rows, where selecting a row opens its session.
func (p *page) sheet(name string) tea.Cmd {
	var batch *batchv1.Batch
	var rows []*batchv1.Row
	loaded := false
	var failed error
	var list *cards.List
	asked, heard, gen := 0, 0, 0
	var made table
	// read fetches the batch and all its rows, showing a toast on explicit refresh or on the first error after success.
	read := func(say bool) tea.Cmd {
		asked++
		at := asked
		return tui.AsyncTo(p.hub, func() func() tea.Cmd {
			got, err := p.service.Get(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
			var listed *batchv1.RowsResponse
			if err == nil {
				// Fetch all rows so the list displays the complete dataset.
				listed, err = p.service.Rows(p.kit.Env.Ctx, &batchv1.RowsRequest{Profile: p.profile, Name: name, Limit: math.MaxInt32})
			}
			return func() tea.Cmd {
				if at <= heard {
					return nil
				}
				heard = at
				told := err != nil && (say || failed == nil)
				loaded, failed = true, err
				if err == nil {
					batch, rows = got.GetBatch(), listed.GetRows()
					gen++
				}
				list.Refresh()
				if told {
					return p.hub.Fail(lang.Reason(err))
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
				return tea.Batch(read(false), follow())
			}
		})
	}
	t := p.kit.Env.Theme
	list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Batch " + plain(name),
		Glyph:   t.Glyphs.Jobs,
		Key:     "batches.rows",
		Context: cards.HubContext,
		Shared:  []string{batchContext},
		Primary: "hub.use",
		Columns: []render.Column{{Right: true}, {Flex: 1}, {Right: true}},
		// Status renders the batch summary in the frame footer.
		Status: func() string {
			if batch == nil {
				return ""
			}
			return strings.Join(p.cells(batch)[1:], render.Dim(" · ", p.kit.Env.Theme))
		},
		Rows: func() [][]string {
			return made.of(gen, p.kit.Env.Theme.ID(), false, func() [][]string {
				out := make([][]string, len(rows))
				for i, row := range rows {
					out[i] = rowCells(row, p.kit.Env.Theme)
				}
				return out
			})
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(rows) {
				return nil
			}
			return rowDetail(rows[i], p.kit.Env.Theme)
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(rows) {
				return nil
			}
			return rowFacts(rows[i])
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
				return tea.Batch(p.toggle(batch), read(false))
			},
			"batches.stats": func(*cards.List, int) tea.Cmd { return p.stats(name) },
			"batches.log":   func(*cards.List, int) tea.Cmd { return p.log(name) },
			"hub.refresh":   func(*cards.List, int) tea.Cmd { return read(true) },
		},
	})
	list.ToggleDetail()
	return tea.Batch(p.hub.Push(list), read(false), follow())
}

// stats loads and opens the batch statistics page.
func (p *page) stats(name string) tea.Cmd {
	p.hub.Busy("Loading statistics...")
	return tui.Call(p.hub, func() (*batchv1.GetResponse, error) {
		return p.service.Get(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
	}, func(got *batchv1.GetResponse) tea.Cmd {
		p.hub.Quiet()
		stats, b := got.GetStatistics(), got.GetBatch()
		return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: plain(name) + " statistics", Key: "batches.stats",
			Lines: func(w int) []string { return statLines(b, stats, w, p.kit.Env.Theme) }}))
	})
}

// statLines renders batch statistics sections for rows, reasoning, tool usage, and tokens.
func statLines(b *batchv1.Batch, stats *batchv1.Statistics, w int, t theme.Theme) []string {
	if stats == nil {
		return []string{"Statistics are available after a run finishes."}
	}
	section := func(title string, facts ...render.Fact) []string {
		return render.Section(title, render.Facts(facts, w, t), t)
	}
	reasoning := []string{"No agent replies were saved."}
	if turns := stats.GetAssistantTurns(); turns > 0 {
		reasoning = render.Facts([]render.Fact{{Label: "Replies", Value: strconv.Itoa(int(turns))},
			{Label: "With reasoning", Value: strconv.Itoa(int(stats.GetWithReasoning()))},
			{Label: "Without", Value: strconv.Itoa(int(stats.GetWithoutReasoning()))}}, w, t)
	}
	tools := []string{"No tools were called."}
	if len(stats.GetTools()) > 0 {
		var cells [][]string
		for _, tool := range stats.GetTools() {
			cells = append(cells, []string{plain(tool.GetName()), strs.Number(float64(tool.GetCount())), strconv.Itoa(int(tool.GetSuccess())),
				strconv.Itoa(int(tool.GetFailure())), strs.Number(tool.GetSuccessRate()) + "%"})
		}
		tools = strings.Split(render.Table([]render.Column{{Title: "Tool", Flex: 1}, {Title: "Calls", Right: true}, {Title: "Succeeded", Right: true},
			{Title: "Failed", Right: true}, {Title: "Rate", Right: true}}, cells, w, t), "\n")
	}
	return render.Blocks(
		section("Rows", render.Fact{Label: "Done", Value: strconv.Itoa(int(b.GetDone()))},
			render.Fact{Label: "Discarded", Value: strconv.Itoa(int(b.GetDiscarded()))}, render.Fact{Label: "Failed", Value: strconv.Itoa(int(b.GetFailed()))},
			render.Fact{Label: "Total", Value: strconv.Itoa(int(b.GetTotal()))},
			render.Fact{Label: "Took", Value: strs.Span(time.Duration(stats.GetDurationSeconds() * float64(time.Second)).Round(time.Second))}),
		render.Section("Reasoning", reasoning, t), render.Section("Tools", tools, t), section("Tokens", render.Fact{Label: "Used", Value: tokens(stats.GetUsage())}))
}

// log opens the batch log page and polls for updates while the batch runs.
func (p *page) log(name string) tea.Cmd {
	var lines []string
	var page *cards.Page
	var read func() tea.Cmd
	read = func() tea.Cmd {
		return tui.Behind(func() func() tea.Cmd {
			got, err := p.service.Get(p.kit.Env.Ctx, &batchv1.NameRequest{Profile: p.profile, Name: name})
			return func() tea.Cmd {
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				lines = logLines(got.GetLog())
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
	page = cards.NewPage(p.kit.Env, cards.PageSpec{Title: plain(name) + " log", Key: "batches.log", Follow: true,
		Lines: func(int) []string { return lines }})
	return tea.Batch(p.hub.Push(page), read())
}

// logLines sanitizes log lines, splitting on carriage returns, or returns a placeholder when empty.
func logLines(log []string) []string {
	var lines []string
	for _, line := range log {
		lines = append(lines, strings.Split(drawable(line), "\n")...)
	}
	if len(lines) == 0 {
		return []string{"No log lines yet."}
	}
	return lines
}

// distributions opens the toolset distributions reference page.
func (p *page) distributions() tea.Cmd {
	lines := distributionLines(p.listed.GetDistributions(), p.kit.Env.Theme)
	return p.hub.Push(cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Distributions", Key: "batches.distributions",
		Lines: func(int) []string { return lines }}))
}

// distributionLines renders available distributions, marking custom entries and listing toolset probabilities.
func distributionLines(distributions []*batchv1.Distribution, t theme.Theme) []string {
	var blocks [][]string
	for _, d := range distributions {
		title := plain(d.GetName())
		if d.GetOwn() {
			title += render.Dim(" · custom", t)
		}
		chances := make([]string, len(d.GetChances()))
		for i, chance := range d.GetChances() {
			chances[i] = fmt.Sprintf("%s %d%%", plain(chance.GetToolsets()), chance.GetPercent())
		}
		blocks = append(blocks, []string{title, render.Dim(drawable(d.GetDescription()), t), strings.Join(chances, ", ")})
	}
	return render.Blocks(blocks...)
}
