// Package app implements the Trajectories screen for listing trajectory files, toggling session saving,
// uploading datasets to Hugging Face, and managing compression jobs.
package app

import (
	"cmp"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"connectrpc.com/connect/v2"
	"go.yaml.in/yaml/v3"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/app"
	"github.com/nickheyer/icebath/v2/internal/profile"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	trajectoriesv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/trajectories/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/trajectories/v1/trajectoriesv1connect"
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

// Screen identifies the trajectories screen.
const Screen = "trajectories"

const trajectoriesContext = "trajectories"

// Polling interval for refreshing files and compression jobs while the screen is visible.
const refresh = 2 * time.Second

// argCompress opens the compression form immediately on screen entry.
const argCompress = "compress"

var trajectoryKeys = []keys.Action{
	{ID: "trajectories.save", Context: trajectoriesContext, Label: "save", Doc: "Toggle saving every session as a trajectory",
		Default: []string{"s"}},
	{ID: "trajectories.upload", Context: trajectoriesContext, Label: "upload",
		Doc: "Upload the selected file to your Hugging Face trajectory dataset", Default: []string{"u"}},
	{ID: "trajectories.stop", Context: trajectoriesContext, Label: "stop", Doc: "Stop or resume the selected compression job",
		Default: []string{"x"}},
}

type screens struct{}

func Register(host *app.App) {
	host.Register(screens{})
}

func (screens) Screens(conn *connect.Client) []tui.Screen {
	service := trajectoriesv1connect.NewTrajectoriesServiceClient(conn)
	return []tui.Screen{{
		ID:      Screen,
		Group:   tui.GroupSessions,
		Order:   61,
		Title:   "Trajectories",
		Short:   "Export sessions as training data and compress them to a token budget",
		Slash:   []string{"trajectories"},
		Usage:   "[@profile] [compress]",
		Actions: trajectoryKeys,
		Where:   map[string]string{trajectoriesContext: "trajectories"},
		Open: func(kit *tui.Kit, argument string) tea.Cmd {
			name, rest := profile.Split(argument)
			return (&page{kit: kit, service: service, profile: name}).open(strings.TrimSpace(rest))
		},
	}}
}

// item represents a row in the list: either a trajectory file or a compression job.
type item struct {
	file *trajectoriesv1.File
	job  *trajectoriesv1.Job
}

type page struct {
	kit     *tui.Kit
	service trajectoriesv1connect.TrajectoriesServiceClient
	profile string
	hub     *cards.Hub
	list    *cards.List
	// Latest fetched files and jobs.
	files  *trajectoriesv1.FilesResponse
	jobs   *trajectoriesv1.JobsResponse
	items  []item
	loaded bool
	err    error
	// Request sequence numbers (asked, heard) and list change counter (gen).
	asked, heard, gen int
	watching          bool
	// Active busy indicator ID, or 0 when idle.
	reading int
}

func (p *page) open(argument string) tea.Cmd {
	t := p.kit.Env.Theme
	p.list = cards.NewList(p.kit.Env, cards.ListSpec{
		Title:   "Trajectories",
		Glyph:   t.Glyphs.Trace,
		Key:     Screen,
		Context: cards.HubContext,
		Shared:  []string{trajectoriesContext},
		Primary: "hub.use",
		Columns: []render.Column{{}, {}, {}},
		Rows: func() [][]string {
			rows := make([][]string, len(p.items))
			for i, it := range p.items {
				rows[i] = p.cells(it)
			}
			return rows
		},
		Group: func(i int) string {
			if p.items[i].file != nil {
				return "Files"
			}
			return "Compressions"
		},
		Detail: func(i int) []string {
			if i < 0 || i >= len(p.items) {
				return nil
			}
			return p.detail(p.items[i])
		},
		Facts: func(i int) []render.Fact {
			if i < 0 || i >= len(p.items) {
				return nil
			}
			return itemFacts(p.items[i])
		},
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No trajectories yet.")
		},
		OnFocus: func(*cards.List) tea.Cmd { return p.watch() },
		Free:    map[string]bool{"hub.add": true, "hub.refresh": true, "trajectories.save": true},
		Hints: func(_ *cards.List, i int) []wm.Hint {
			saving := wm.Hint{Action: "trajectories.save", Label: "save"}
			if p.files.GetSaving() {
				saving.Label = "stop saving"
			}
			compress := wm.Hint{Action: "hub.add", Label: "compress"}
			if i < 0 || i >= len(p.items) {
				return []wm.Hint{compress, saving}
			}
			if p.items[i].file != nil {
				return []wm.Hint{{Action: "hub.use", Label: "compress"}, {Action: "trajectories.upload", Label: "upload"}, saving}
			}
			hints := []wm.Hint{{Action: "hub.use", Label: "metrics"}}
			switch p.items[i].job.GetState() {
			case "running":
				hints = append(hints, wm.Hint{Action: "trajectories.stop", Label: "stop"})
			case "done":
				hints = append(hints, wm.Hint{Action: "hub.remove", Label: "forget"})
			default:
				hints = append(hints, wm.Hint{Action: "trajectories.stop", Label: "continue"}, wm.Hint{Action: "hub.remove", Label: "forget"})
			}
			return append(hints, compress)
		},
		Actions: map[string]func(*cards.List, int) tea.Cmd{
			"hub.use": func(_ *cards.List, i int) tea.Cmd {
				if it := p.items[i]; it.file != nil {
					return p.compress(it.file.GetPath())
				}
				return p.sheet(p.items[i].job.GetId())
			},
			"hub.add":           func(*cards.List, int) tea.Cmd { return p.compress("") },
			"trajectories.save": func(*cards.List, int) tea.Cmd { return p.save() },
			"trajectories.upload": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.items) || p.items[i].file == nil {
					return nil
				}
				return p.upload(p.items[i].file)
			},
			"trajectories.stop": func(_ *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.items) || p.items[i].job == nil {
					return nil
				}
				return p.toggle(p.items[i].job)
			},
			"hub.remove": func(l *cards.List, i int) tea.Cmd {
				if i < 0 || i >= len(p.items) || p.items[i].job == nil || p.items[i].job.GetState() == "running" {
					return nil
				}
				id := p.items[i].job.GetId()
				l.Confirm(cards.Question{Text: "Forget compression " + id + "? Its output files will remain.", Verb: "Forget"},
					func() tea.Cmd { return p.forget(id) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.reading = p.hub.Busy("Loading trajectories...")
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.reading = p.hub.Busy("Loading trajectories...")
	var then func() tea.Cmd
	if argument == argCompress {
		then = func() tea.Cmd { return p.compress("") }
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// timeOf returns the time in a stamp, or the zero time when the stamp is nil
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// stateWords returns the styled status label for a compression job state.
func stateWords(state string, t theme.Theme) string {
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
	return render.Dim(strs.Capital(state), t)
}

func (p *page) cells(it item) []string {
	t := p.kit.Env.Theme
	if f := it.file; f != nil {
		return []string{f.GetTitle(), render.Dim(strs.Count(int(f.GetLines()), "trajectory"), t), render.Dim(strs.Size(float64(f.GetSize())), t)}
	}
	j := it.job
	progress := fmt.Sprintf("%d of %d", j.GetDone(), j.GetTotal())
	if j.GetOptions().GetDry() {
		progress += ", dry run"
	}
	return []string{shortPath(j.GetOptions().GetInput()), render.Dim(progress, t), stateWords(j.GetState(), t)}
}

// shortPath returns the last two path segments for compact row display.
func shortPath(path string) string {
	parts := strings.Split(strings.ReplaceAll(path, "\\", "/"), "/")
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return strings.Join(parts, "/")
}

// detail returns the failure or stop reason for a compression job.
func (p *page) detail(it item) []string {
	if j := it.job; j != nil && j.GetReason() != "" {
		return []string{render.Warm(strs.Full(j.GetReason()), p.kit.Env.Theme)}
	}
	return nil
}

// itemFacts returns metadata key-value pairs for the selected file or compression job.
func itemFacts(it item) []render.Fact {
	if f := it.file; f != nil {
		return []render.Fact{{Label: "Path", Value: f.GetPath()}, {Label: "Modified", Value: strs.Relative(timeOf(f.GetModified()))},
			{Label: "Uploads as", Value: f.GetName()}}
	}
	j := it.job
	into := ""
	if !j.GetOptions().GetDry() {
		into = j.GetOutput()
	}
	return []render.Fact{{Label: "Started", Value: strs.Relative(timeOf(j.GetStarted()))}, {Label: "Input", Value: j.GetOptions().GetInput()},
		{Label: "Output", Value: into}, {Label: "Compressed", Value: strconv.Itoa(int(j.GetCompressed()))},
		{Label: "Under budget", Value: strconv.Itoa(int(j.GetSkipped()))}, {Label: "Failed", Value: strconv.Itoa(int(j.GetFailed()))},
		{Label: "Summaries", Value: strconv.Itoa(int(j.GetSummaries()))}}
}

// load reloads files and jobs, applying the latest response and invoking then afterward.
func (p *page) load(then func() tea.Cmd) tea.Cmd {
	p.asked++
	at := p.asked
	files, jobs := p.files, p.jobs
	return tui.AsyncTo(p.hub, func() func() tea.Cmd {
		readFiles, err := p.service.Files(p.kit.Env.Ctx, &trajectoriesv1.FilesRequest{Profile: p.profile})
		var readJobs *trajectoriesv1.JobsResponse
		if err == nil {
			readJobs, err = p.service.Jobs(p.kit.Env.Ctx, &trajectoriesv1.JobsRequest{Profile: p.profile})
		}
		same := err == nil && files != nil && jobs != nil && proto.Equal(readFiles, files) && proto.Equal(readJobs, jobs)
		return func() tea.Cmd {
			var cmds []tea.Cmd
			if at > p.heard {
				p.heard = at
				// Show a toast on new errors or when the user manually triggered a refresh.
				if err != nil && (p.reading != 0 || p.err == nil || lang.Reason(err) != lang.Reason(p.err)) {
					cmds = append(cmds, p.hub.Fail(lang.Reason(err)))
				}
				p.hub.Over(p.reading)
				p.reading = 0
				p.loaded, p.err = true, err
				if err == nil && !same {
					p.files, p.jobs = readFiles, readJobs
					p.items = p.items[:0]
					for _, f := range readFiles.GetFiles() {
						p.items = append(p.items, item{file: f})
					}
					for _, j := range readJobs.GetJobs() {
						p.items = append(p.items, item{job: j})
					}
					p.gen++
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

func (p *page) watch() tea.Cmd {
	if p.watching {
		return nil
	}
	p.watching = true
	return p.tick()
}

func (p *page) tick() tea.Cmd {
	return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
		switch {
		case !p.hub.Shown():
			p.watching = false
			return nil
		case p.hub.Waiting():
			return p.tick()
		}
		return tea.Batch(p.load(nil), p.tick())
	})
}

// save toggles automatic session trajectory saving.
func (p *page) save() tea.Cmd {
	on := !p.files.GetSaving()
	p.hub.Busy("Updating setting...")
	return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &trajectoriesv1.SaveRequest{Profile: p.profile, On: on})
	}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// upload opens the form to upload a trajectory file to Hugging Face.
func (p *page) upload(file *trajectoriesv1.File) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Upload " + file.GetTitle(),
		Intro: []string{"Upload to your Hugging Face trajectory dataset at " + strs.Line(term.StripToolMetadata(term.SanitizeDisplay(file.GetName()))) +
			", with known secrets masked."},
		Fields: []cards.Field{
			{ID: "public", Label: "Public", Kind: cards.FieldBool, Value: "false",
				Help: "Make the dataset public if creating it now; otherwise private."},
			{ID: "token", Label: "Token", Kind: cards.FieldSecret, Help: "Hugging Face write token."},
		},
		Submit: "Upload",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			p.hub.Busy("Uploading to Hugging Face...")
			f.SetBusy(true)
			request := &trajectoriesv1.UploadRequest{Profile: p.profile, Path: file.GetPath(), Public: values["public"] == "true",
				Token: strings.TrimSpace(values["token"])}
			return tui.Async(func() func() tea.Cmd {
				sent, err := p.service.Upload(p.kit.Env.Ctx, request)
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(lang.Reason(err))
					}
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(sent.GetMessage()))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// number returns n as form field text, or an empty string when n is zero
func number(n int64) string {
	if n == 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

// yamlOf and fromYAML convert picker values to and from YAML text.
func yamlOf(value string) string {
	out, _ := yaml.Marshal(value)
	return strings.TrimSpace(string(out))
}

func fromYAML(value string) string {
	var out string
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// compress opens a form, prefilled from the settings defaults, that starts a compression for a file or a folder
func (p *page) compress(input string) tea.Cmd {
	defaults := p.files.GetDefaults()
	fields := []cards.Field{
		{ID: "input", Label: "Trajectories", Value: input, Required: true, Path: cards.PathFile,
			Help: "A trajectory JSONL file, or a folder with such files."},
		{ID: "target", Label: "Token budget", Kind: cards.FieldNumber, Value: number(int64(defaults.GetTarget())),
			Help: "Token limit for a compressed trajectory."},
		{ID: "tokenizer", Label: "Tokenizer", Value: defaults.GetTokenizer(), Required: true,
			Help: "Training model tokenizer: a Hugging Face repository or local folder."},
		{ID: "model", Label: "Helper model", Kind: cards.FieldChoice, Picked: true, Help: "Model for generating summaries."},
		{ID: "dry", Label: "Plan only", Kind: cards.FieldBool, Value: "false",
			Help: "Estimate the work without generating summaries or writing files."},
		{ID: "output", Label: "Output", Path: cards.PathFile, More: true,
			Help: "Output file or folder for compressed trajectories."},
		{ID: "summary", Label: "Summary size", Kind: cards.FieldNumber, Value: number(int64(defaults.GetSummary())), More: true,
			Help: "Target token count for the summary replacing the middle of each trajectory."},
		{ID: "sample", Label: "Sample", Unit: "%", More: true,
			Help: "Percentage of trajectories to sample randomly."},
		{ID: "seed", Label: "Seed", Kind: cards.FieldNumber, Value: number(defaults.GetSeed()), More: true,
			Help: "Random seed for repeatable sampling."},
	}
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title:  "Compress trajectories",
		Intro:  []string{"Trajectories over the budget have their middle summarized by a helper model."},
		Fields: fields,
		Submit: "Compress",
		Pick: func(f *cards.Form, field cards.Field) tea.Cmd {
			if field.ID != "model" {
				return nil
			}
			ask := tui.Ask{Title: "Helper model", Key: field.ID, Item: true, Profile: p.profile, Verb: "Use",
				Values: map[string]string{field.ID: yamlOf(f.Values()[field.ID])},
				Done:   func(values map[string]string) tea.Cmd { return f.Commit(field.ID, fromYAML(values[field.ID])) }}
			cmd, ok := p.kit.Choose(p.hub, providerconfig.PickModel, ask)
			if !ok {
				return p.hub.Fail("Model picker unavailable. Specify provider:model via /trajectory compress --model.")
			}
			return cmd
		},
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			o := &trajectoriesv1.CompressOptions{Input: strings.TrimSpace(values["input"]), Output: strings.TrimSpace(values["output"]),
				Tokenizer: strings.TrimSpace(values["tokenizer"]), Model: strings.TrimSpace(values["model"]), Dry: values["dry"] == "true"}
			for _, field := range []struct {
				id   string
				into *int32
			}{{"target", &o.Target}, {"summary", &o.Summary}} {
				if text := strings.TrimSpace(values[field.id]); text != "" {
					n, err := strconv.Atoi(text)
					if err != nil || n < 0 {
						return p.hub.Fail("Token budget and summary size must be non-negative integers.")
					}
					*field.into = int32(n)
				}
			}
			if text := strings.TrimSpace(values["seed"]); text != "" {
				seed, err := strconv.ParseInt(text, 10, 64)
				if err != nil {
					return p.hub.Fail("Seed must be an integer.")
				}
				o.Seed = seed
			}
			if text := strings.TrimSuffix(strings.TrimSpace(values["sample"]), "%"); text != "" {
				percent, err := strconv.ParseFloat(text, 64)
				if err != nil || math.IsNaN(percent) || math.IsInf(percent, 0) || percent < 0 || percent > 100 {
					return p.hub.Fail("Enter a percentage from 0 to 100.")
				}
				o.Sample = percent
			}
			p.hub.Busy("Starting compression...")
			f.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				started, err := p.service.Compress(p.kit.Env.Ctx, &trajectoriesv1.CompressRequest{Profile: p.profile, Options: o})
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(lang.Reason(err))
					}
					id := started.GetJob().GetId()
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Started compression "+id+"."),
						p.load(func() tea.Cmd { return p.sheet(id) }))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// toggle stops a running compression or resumes a stopped, failed, or interrupted one.
func (p *page) toggle(j *trajectoriesv1.Job) tea.Cmd {
	request := &trajectoriesv1.JobRequest{Profile: p.profile, Id: j.GetId()}
	switch j.GetState() {
	case "done":
		return p.hub.Done("Compression " + j.GetId() + " is already complete.")
	case "running":
		p.hub.Busy("Stopping compression...")
		return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
			return p.service.Stop(p.kit.Env.Ctx, request)
		}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
		})
	}
	p.hub.Busy("Resuming compression...")
	return tui.Call(p.hub, func() (*trajectoriesv1.JobResponse, error) {
		return p.service.Continue(p.kit.Env.Ctx, request)
	}, func(*trajectoriesv1.JobResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Resumed compression "+j.GetId()+"."), p.load(nil))
	})
}

// forget removes a completed compression job record.
func (p *page) forget(id string) tea.Cmd {
	p.hub.Busy("Removing compression...")
	return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
		return p.service.Remove(p.kit.Env.Ctx, &trajectoriesv1.JobRequest{Profile: p.profile, Id: id})
	}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// metrics formats the detail view for a compression job at width w.
func metrics(j *trajectoriesv1.Job, w int, t theme.Theme) []string {
	o := j.GetOptions()
	head := []string{stateWords(j.GetState(), t)}
	if j.GetReason() != "" {
		head = append(head, render.Warm(strs.Full(j.GetReason()), t))
	}
	into, model := "", ""
	if !o.GetDry() {
		into, model = j.GetOutput(), cmp.Or(o.GetModel(), "Trajectory summaries helper model")
	}
	n := func(v int32) string { return strconv.Itoa(int(v)) }
	run := render.Facts([]render.Fact{{Label: "Input", Value: o.GetInput()}, {Label: "Output", Value: into}, {Label: "Summary model", Value: model},
		{Label: "Done", Value: fmt.Sprintf("%d of %d", j.GetDone(), j.GetTotal())}, {Label: "Compressed", Value: n(j.GetCompressed())},
		{Label: "Under budget", Value: n(j.GetSkipped())}, {Label: "Failed", Value: n(j.GetFailed())},
		{Label: "Timed out", Value: n(j.GetTimeouts())}, {Label: "In flight", Value: n(j.GetInFlight())},
		{Label: "Summary calls", Value: n(j.GetSummaries())}, {Label: "Metrics file", Value: j.GetMetricsFile()}}, w, t)
	m := j.GetMetrics()
	if m == nil {
		return render.Blocks(head, run)
	}
	percent := func(f float64) string { return strconv.FormatFloat(f*100, 'f', 1, 64) + "%" }
	section := func(title string, facts ...render.Fact) []string {
		return render.Section(title, render.Facts(facts, w, t), t)
	}
	var compressed []string
	if m.GetCompressed() > 0 {
		compressed = section("Compressed",
			render.Fact{Label: "Tokens retained", Value: percent(m.GetAverageRatio()) + " on average"},
			render.Fact{Label: "Tokens saved", Value: strs.Number(m.GetAverageSaved()) + " on average"},
			render.Fact{Label: "Turns removed", Value: strs.Number(m.GetAverageRemoved()) + " on average"},
			render.Fact{Label: "Ratios", Value: fmt.Sprintf("%s to %s, median %s", percent(m.GetRatioMin()), percent(m.GetRatioMax()),
				percent(m.GetRatioMedian()))},
			render.Fact{Label: "Tokens saved range", Value: fmt.Sprintf("%s to %s, median %s", strs.Thousands(m.GetSavedMin()),
				strs.Thousands(m.GetSavedMax()), strs.Thousands(m.GetSavedMedian()))})
	}
	return render.Blocks(head, run,
		section("Tokens", render.Fact{Label: "Before", Value: strs.Thousands(m.GetTokensBefore())},
			render.Fact{Label: "After", Value: strs.Thousands(m.GetTokensAfter())}, render.Fact{Label: "Saved", Value: strs.Thousands(m.GetTokensSaved())},
			render.Fact{Label: "Ratio", Value: percent(m.GetRatio())}),
		section("Turns", render.Fact{Label: "Before", Value: strs.Thousands(m.GetTurnsBefore())},
			render.Fact{Label: "After", Value: strs.Thousands(m.GetTurnsAfter())}, render.Fact{Label: "Removed", Value: strs.Thousands(m.GetTurnsRemoved())}),
		section("Trajectories", render.Fact{Label: "Total", Value: n(m.GetTotal())}, render.Fact{Label: "Compressed", Value: n(m.GetCompressed())},
			render.Fact{Label: "Under budget", Value: n(m.GetSkipped())}, render.Fact{Label: "Still over", Value: n(m.GetOverLimit())},
			render.Fact{Label: "Failed", Value: n(m.GetFailed())}),
		compressed,
		section("Summaries", render.Fact{Label: "Requested", Value: n(m.GetSummaries())}, render.Fact{Label: "Failed", Value: n(m.GetSummaryErrors())},
			render.Fact{Label: "Succeeded", Value: percent(m.GetSuccessRate())},
			render.Fact{Label: "Duration", Value: strs.Span(time.Duration(m.GetDurationSeconds() * float64(time.Second)).Round(time.Second))}))
}

// sheet opens a live-updating detail page for a compression job.
func (p *page) sheet(id string) tea.Cmd {
	var job *trajectoriesv1.Job
	var sheet *cards.Page
	var read func() tea.Cmd
	read = func() tea.Cmd {
		return tui.Behind(func() func() tea.Cmd {
			got, err := p.service.Job(p.kit.Env.Ctx, &trajectoriesv1.JobRequest{Profile: p.profile, Id: id})
			return func() tea.Cmd {
				if err != nil {
					return p.hub.Fail(lang.Reason(err))
				}
				job = got.GetJob()
				if job.GetState() != "running" || !p.hub.Shown() || !p.hub.Holds(sheet) {
					return nil
				}
				return tui.After(p.kit.Env.Ctx, refresh, func() tea.Cmd {
					if !p.hub.Shown() || !p.hub.Holds(sheet) {
						return nil
					}
					return read()
				})
			}
		})
	}
	sheet = cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Compression " + id, Key: "trajectories.job",
		Lines: func(w int) []string {
			if job == nil {
				return []string{render.Dim("Loading compression...", p.kit.Env.Theme)}
			}
			return metrics(job, w, p.kit.Env.Theme)
		}})
	return tea.Batch(p.hub.Push(sheet), read())
}
