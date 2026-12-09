// Package app is the Trajectories screen. It lists the trajectory files that the profile keeps with their sizes, turns saving every session
// as a trajectory on and off, sends a file to the user's Hugging Face dataset, and compresses a file or a folder to the token budget. It
// follows each compression with its metrics and can stop, continue and forget it
package app

import (
	"cmp"
	"fmt"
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

// Screen identifies the trajectories screen
const Screen = "trajectories"

const trajectoriesContext = "trajectories"

// How often the files and the compressions are read again while the screen is shown
const refresh = 2 * time.Second

// argCompress is the screen argument that opens the compress form over the list
const argCompress = "compress"

var trajectoryKeys = []keys.Action{
	{ID: "trajectories.save", Context: trajectoriesContext, Label: "save", Doc: "Save every session as a trajectory, or stop",
		Default: []string{"s"}},
	{ID: "trajectories.upload", Context: trajectoriesContext, Label: "upload",
		Doc: "Send the selected file to your Hugging Face dataset of trajectories", Default: []string{"u"}},
	{ID: "trajectories.stop", Context: trajectoriesContext, Label: "stop", Doc: "Stop or resume the selected compression",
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

// item is one list row: a trajectory file or a compression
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
	// files and jobs are the files and the compressions from the last read
	files  *trajectoriesv1.FilesResponse
	jobs   *trajectoriesv1.JobsResponse
	items  []item
	loaded bool
	err    error
	// asked numbers each read request, heard is the number for the last read applied, and gen counts the reads that changed the list
	asked, heard, gen int
	watching          bool
	// reading is the number of the busy note that shows while the user waits for a read, and zero while no one waits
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
				l.Confirm(cards.Question{Text: "Forget the compression " + id + "? Its output files are kept.", Verb: "Forget"},
					func() tea.Cmd { return p.forget(id) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.reading = p.hub.Busy("Reading the trajectories...")
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.reading = p.hub.Busy("Reading the trajectories...")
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

// stateWords returns the user-facing label for a compression state, in a color that matches the state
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

func (p *page) cells(it item) []string {
	t := p.kit.Env.Theme
	if f := it.file; f != nil {
		return []string{f.GetTitle(), render.Dim(strs.Count(int(f.GetLines()), "trajectory"), t), render.Dim(strs.Size(float64(f.GetSize())), t)}
	}
	j := it.job
	progress := fmt.Sprintf("%d of %d", j.GetDone(), j.GetTotal())
	if j.GetOptions().GetDry() {
		progress += ", planned only"
	}
	return []string{shortPath(j.GetOptions().GetInput()), render.Dim(progress, t), stateWords(j.GetState(), t)}
}

// Last two parts of a path, which tell a file apart in a row
func shortPath(path string) string {
	parts := strings.Split(strings.ReplaceAll(path, "\\", "/"), "/")
	if len(parts) > 2 {
		parts = parts[len(parts)-2:]
	}
	return strings.Join(parts, "/")
}

// detail returns the line under the list about a compression that stopped early: why. Every other fact is laid out by itemFacts.
func (p *page) detail(it item) []string {
	if j := it.job; j != nil && j.GetReason() != "" {
		return []string{render.Warm(strs.Full(j.GetReason()), p.kit.Env.Theme)}
	}
	return nil
}

// itemFacts returns a row's labeled values: a file's path, change time and upload name, or a compression's start, input, output and
// counts.
func itemFacts(it item) []render.Fact {
	if f := it.file; f != nil {
		return []render.Fact{{Label: "Path", Value: f.GetPath()}, {Label: "Changed", Value: strs.Relative(timeOf(f.GetModified()))},
			{Label: "Uploads as", Value: f.GetName()}}
	}
	j := it.job
	into := ""
	if !j.GetOptions().GetDry() {
		into = j.GetOutput()
	}
	return []render.Fact{{Label: "Started", Value: strs.Relative(timeOf(j.GetStarted()))}, {Label: "From", Value: j.GetOptions().GetInput()},
		{Label: "Into", Value: into}, {Label: "Compressed", Value: strconv.Itoa(int(j.GetCompressed()))},
		{Label: "Under the budget", Value: strconv.Itoa(int(j.GetSkipped()))}, {Label: "Failed", Value: strconv.Itoa(int(j.GetFailed()))},
		{Label: "Summaries", Value: strconv.Itoa(int(j.GetSummaries()))}}
}

// Reads the files and the compressions again, then runs then. A read that answers after one asked later is dropped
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
				// A failed read raises a toast when the failure is new or the user waits on the read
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

// Turns saving every session as a trajectory on or off
func (p *page) save() tea.Cmd {
	on := !p.files.GetSaving()
	p.hub.Busy("Changing it...")
	return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &trajectoriesv1.SaveRequest{Profile: p.profile, On: on})
	}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// upload sends the file to the user's Hugging Face trajectory dataset. Its form asks whether a new dataset is public, and asks for a token
// when the profile has no token
func (p *page) upload(file *trajectoriesv1.File) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Upload " + file.GetTitle(),
		Intro: []string{"It goes to your dataset of trajectories on Hugging Face at " + strs.Line(term.StripToolMetadata(term.SanitizeDisplay(file.GetName()))) +
			", every secret icebath knows masked."},
		Fields: []cards.Field{
			{ID: "public", Label: "Public", Kind: cards.FieldBool, Value: "false",
				Help: "Make the dataset public if it is made now. It is private otherwise."},
			{ID: "token", Label: "Token", Kind: cards.FieldSecret, Help: "A Hugging Face token that may write."},
		},
		Submit: "Upload",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			p.hub.Busy("Sending to Hugging Face...")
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

// yamlOf encodes a value as YAML for the pickers, and fromYAML decodes the YAML text that a picker returns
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
				return p.hub.Fail("No model picker is available here. Set one as provider:model with /trajectory compress --model.")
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
						return p.hub.Fail("The budget and the summary size must be whole token counts.")
					}
					*field.into = int32(n)
				}
			}
			if text := strings.TrimSpace(values["seed"]); text != "" {
				seed, err := strconv.ParseInt(text, 10, 64)
				if err != nil {
					return p.hub.Fail("The seed is a whole number.")
				}
				o.Seed = seed
			}
			if text := strings.TrimSuffix(strings.TrimSpace(values["sample"]), "%"); text != "" {
				percent, err := strconv.ParseFloat(text, 64)
				if err != nil {
					return p.hub.Fail("The sample is a percent. Type a number from 0 to 100.")
				}
				o.Sample = percent
			}
			p.hub.Busy("Starting the compression...")
			f.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				started, err := p.service.Compress(p.kit.Env.Ctx, &trajectoriesv1.CompressRequest{Profile: p.profile, Options: o})
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(lang.Reason(err))
					}
					id := started.GetJob().GetId()
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done("Started the compression "+id+"."),
						p.load(func() tea.Cmd { return p.sheet(id) }))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// toggle stops a running compression, or continues a compression that stopped, failed or was cut short
func (p *page) toggle(j *trajectoriesv1.Job) tea.Cmd {
	request := &trajectoriesv1.JobRequest{Profile: p.profile, Id: j.GetId()}
	switch j.GetState() {
	case "done":
		return p.hub.Done("The compression " + j.GetId() + " is done.")
	case "running":
		p.hub.Busy("Stopping it...")
		return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
			return p.service.Stop(p.kit.Env.Ctx, request)
		}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
		})
	}
	p.hub.Busy("Going on with it...")
	return tui.Call(p.hub, func() (*trajectoriesv1.JobResponse, error) {
		return p.service.Continue(p.kit.Env.Ctx, request)
	}, func(*trajectoriesv1.JobResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Going on with the compression "+j.GetId()+"."), p.load(nil))
	})
}

// Forgets a compression that ended
func (p *page) forget(id string) tea.Cmd {
	p.hub.Busy("Forgetting it...")
	return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
		return p.service.Remove(p.kit.Env.Ctx, &trajectoriesv1.JobRequest{Profile: p.profile, Id: id})
	}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// metrics returns a compression page's lines at width w: its state and progress, then once it ended its metrics, each group a section of
// kit facts.
func metrics(j *trajectoriesv1.Job, w int, t theme.Theme) []string {
	o := j.GetOptions()
	head := []string{stateWords(j.GetState(), t)}
	if j.GetReason() != "" {
		head = append(head, render.Warm(strs.Full(j.GetReason()), t))
	}
	into, model := "", ""
	if !o.GetDry() {
		into, model = j.GetOutput(), cmp.Or(o.GetModel(), "The Trajectory summaries helper model")
	}
	n := func(v int32) string { return strconv.Itoa(int(v)) }
	run := render.Facts([]render.Fact{{Label: "From", Value: o.GetInput()}, {Label: "Into", Value: into}, {Label: "Summaries by", Value: model},
		{Label: "Done", Value: fmt.Sprintf("%d of %d", j.GetDone(), j.GetTotal())}, {Label: "Compressed", Value: n(j.GetCompressed())},
		{Label: "Under the budget", Value: n(j.GetSkipped())}, {Label: "Failed", Value: n(j.GetFailed())},
		{Label: "Took too long", Value: n(j.GetTimeouts())}, {Label: "Running now", Value: n(j.GetInFlight())},
		{Label: "Summaries asked", Value: n(j.GetSummaries())}, {Label: "Metrics file", Value: j.GetMetricsFile()}}, w, t)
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
			render.Fact{Label: "Tokens kept", Value: percent(m.GetAverageRatio()) + " on average"},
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
			render.Fact{Label: "Under the budget", Value: n(m.GetSkipped())}, render.Fact{Label: "Still over", Value: n(m.GetOverLimit())},
			render.Fact{Label: "Failed", Value: n(m.GetFailed())}),
		compressed,
		section("Summaries", render.Fact{Label: "Asked", Value: n(m.GetSummaries())}, render.Fact{Label: "Failed", Value: n(m.GetSummaryErrors())},
			render.Fact{Label: "Succeeded", Value: percent(m.GetSuccessRate())},
			render.Fact{Label: "Took", Value: strs.Span(time.Duration(m.GetDurationSeconds() * float64(time.Second)).Round(time.Second))}))
}

// sheet shows one compression with its metrics, and reads it again while it runs and the page is shown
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
				return tui.Behind(func() func() tea.Cmd {
					time.Sleep(refresh)
					return func() tea.Cmd { return read() }
				})
			}
		})
	}
	sheet = cards.NewPage(p.kit.Env, cards.PageSpec{Title: "Compression " + id, Key: "trajectories.job",
		Lines: func(w int) []string {
			if job == nil {
				return []string{render.Dim("Reading the compression...", p.kit.Env.Theme)}
			}
			return metrics(job, w, p.kit.Env.Theme)
		}})
	return tea.Batch(p.hub.Push(sheet), read())
}
