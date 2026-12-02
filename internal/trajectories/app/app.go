// The screen of Trajectories: the files of trajectories the profile keeps with their size, saving every session as one on and off, sending
// a file to the person's Hugging Face dataset, and compressing a file or a folder to the token budget, each compression followed with its
// metrics, stopped, continued and forgotten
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
	"github.com/nickheyer/icebath/v2/pkg/tui"
	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Screen of the trajectories
const Screen = "trajectories"

const trajectoriesContext = "trajectories"

// How often the files and the compressions are read again while the screen is shown
const refresh = 2 * time.Second

// What the argument of the screen opens over the list
const argCompress = "compress"

var trajectoryKeys = []keys.Action{
	{ID: "trajectories.save", Context: trajectoriesContext, Label: "save", Doc: "Save every session as a trajectory, or stop",
		Default: []string{"s"}},
	{ID: "trajectories.upload", Context: trajectoriesContext, Label: "upload",
		Doc: "Send the file in hand to your Hugging Face dataset of trajectories", Default: []string{"u"}},
	{ID: "trajectories.stop", Context: trajectoriesContext, Label: "stop", Doc: "Stop the compression in hand, or go on with it",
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
		Short:   "Sessions kept as the trajectories training tools read, and compressed to a budget",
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

// One row of the list: a file of trajectories or a compression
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
	// What was last read: the files and the compressions
	files  *trajectoriesv1.FilesResponse
	jobs   *trajectoriesv1.JobsResponse
	items  []item
	loaded bool
	err    error
	// Count of the reads asked and the newest one shown, and of the times what was read changed
	asked, heard, gen int
	watching          bool
	reading           bool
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
		Banner: func() string {
			if p.files == nil {
				return ""
			}
			if p.files.GetSaving() {
				return render.Good(t.Glyphs.Active+" Every session is saved as each reply ends", t)
			}
			return render.Dim(t.Glyphs.Hollow+" Sessions are not saved, "+p.kit.Env.Keys.Display("trajectories.save")+" saves them", t)
		},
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
		Empty: func() string {
			if !p.loaded {
				return ""
			}
			return tui.Waiting(p.loaded, p.err, "No trajectories yet. Press "+p.kit.Env.Keys.Display("trajectories.save")+" to save every "+
				"session as one, save a session with /save trajectory, or run a batch.")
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
				l.Confirm(cards.Question{Text: "Forget the compression " + id + "? What it wrote stays where it is.", Verb: "Forget"},
					func() tea.Cmd { return p.forget(id) })
				return nil
			},
			"hub.refresh": func(*cards.List, int) tea.Cmd {
				p.hub.Busy("Reading the trajectories…")
				p.reading = true
				return p.load(nil)
			},
		},
	})
	p.list.ToggleDetail()
	hub, cmd := p.kit.Show(Screen, p.list)
	p.hub = hub
	p.hub.Busy("Reading the trajectories…")
	p.reading = true
	var then func() tea.Cmd
	if argument == argCompress {
		then = func() tea.Cmd { return p.compress("") }
	}
	return tea.Batch(cmd, p.load(then), p.watch())
}

// Time of a stamp, zero for none
func timeOf(stamp *timestamppb.Timestamp) time.Time {
	if stamp == nil {
		return time.Time{}
	}
	return stamp.AsTime()
}

// What a person calls the state of a compression, in the colour of what it means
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

func (p *page) detail(it item) []string {
	t := p.kit.Env.Theme
	if f := it.file; f != nil {
		return []string{render.Dim("changed "+render.Relative(timeOf(f.GetModified())), t), f.GetPath(),
			render.Dim("An upload puts it at "+f.GetName()+" in your dataset of trajectories.", t)}
	}
	j := it.job
	lines := []string{render.Dim("started "+render.Relative(timeOf(j.GetStarted())), t), "From " + j.GetOptions().GetInput()}
	if !j.GetOptions().GetDry() {
		lines = append(lines, "Into "+j.GetOutput())
	}
	lines = append(lines, fmt.Sprintf("%d compressed, %d under the budget, %d failed, %d summaries.", j.GetCompressed(), j.GetSkipped(),
		j.GetFailed(), j.GetSummaries()))
	if j.GetReason() != "" {
		lines = append(lines, render.Warm(strs.Full(j.GetReason()), t))
	}
	return lines
}

// Reads the files and the compressions again, then runs then; a read that answers after one asked later is dropped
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
				if p.reading {
					p.reading = false
					p.hub.Quiet()
					if err != nil && len(p.items) > 0 {
						cmds = append(cmds, p.hub.Fail(tui.Reason(err)))
					}
				}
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
	p.hub.Busy("Changing it…")
	return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
		return p.service.Save(p.kit.Env.Ctx, &trajectoriesv1.SaveRequest{Profile: p.profile, On: on})
	}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// Sends the file to the person's Hugging Face dataset of trajectories, asking whether a dataset made for it is public and for a token when
// the profile keeps none
func (p *page) upload(file *trajectoriesv1.File) tea.Cmd {
	form := cards.NewForm(p.kit.Env, cards.FormSpec{
		Title: "Upload " + file.GetTitle(),
		Intro: []string{"It goes to your dataset of trajectories on Hugging Face at " + file.GetName() + ", every secret icebath knows masked."},
		Fields: []cards.Field{
			{ID: "public", Label: "Public", Kind: cards.FieldBool, Value: "false",
				Help: "Make the dataset public if it is made now. It is private otherwise."},
			{ID: "token", Label: "Token", Kind: cards.FieldSecret, Placeholder: "the profile's own",
				Help: "A Hugging Face token that may write. Left empty, the one the profile keeps as HF_TOKEN is used."},
		},
		Submit: "Upload",
		Done: func(f *cards.Form, values map[string]string) tea.Cmd {
			p.hub.Busy("Sending to Hugging Face…")
			f.SetBusy(true)
			request := &trajectoriesv1.UploadRequest{Profile: p.profile, Path: file.GetPath(), Public: values["public"] == "true",
				Token: strings.TrimSpace(values["token"])}
			return tui.Async(func() func() tea.Cmd {
				sent, err := p.service.Upload(p.kit.Env.Ctx, request)
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(tui.Reason(err))
					}
					return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(sent.GetMessage()))
				}
			})
		},
	})
	return p.hub.Push(form)
}

// Text of a number of a form, empty for none
func number(n int64) string {
	if n == 0 {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

// A value as the pickers take it, held as YAML, and the text one they hand back holds
func yamlOf(value string) string {
	out, _ := yaml.Marshal(value)
	return strings.TrimSpace(string(out))
}

func fromYAML(value string) string {
	var out string
	yaml.Unmarshal([]byte(value), &out)
	return out
}

// Starts a compression of a file or a folder from a form filled in with what the settings give
func (p *page) compress(input string) tea.Cmd {
	defaults := p.files.GetDefaults()
	fields := []cards.Field{
		{ID: "input", Label: "Trajectories", Value: input, Required: true, Path: cards.PathFile, Placeholder: "trajectories.jsonl",
			Help: "A JSONL file of trajectories, or a folder of them."},
		{ID: "target", Label: "Token budget", Kind: cards.FieldNumber, Value: number(int64(defaults.GetTarget())),
			Help: "The most tokens a trajectory may hold once compressed."},
		{ID: "tokenizer", Label: "Tokenizer", Value: defaults.GetTokenizer(),
			Help: "The tokenizer of the model to train, a Hugging Face repository or a folder of its files."},
		{ID: "model", Label: "Helper model", Kind: cards.FieldChoice, Picked: true, Says: func(value string) string {
			if value == "" {
				return "That of Trajectory summaries"
			}
			return value
		}, Help: "The model that writes the summaries. Left as it is, the helper model of Trajectory summaries under Helper models does."},
		{ID: "dry", Label: "Plan only", Kind: cards.FieldBool, Value: "false",
			Help: "Count and plan without asking for summaries or writing anything."},
		{ID: "output", Label: "Output", Path: cards.PathFile, Placeholder: "beside it, named with _compressed", More: true,
			Help: "The file or folder the compressed trajectories go to."},
		{ID: "summary", Label: "Summary size", Kind: cards.FieldNumber, Value: number(int64(defaults.GetSummary())), More: true,
			Help: "The tokens a summary that takes the place of the middle aims at."},
		{ID: "sample", Label: "Sample", Placeholder: "every one", More: true,
			Help: "The percent of the trajectories to compress, chosen at random, such as 10."},
		{ID: "seed", Label: "Seed", Kind: cards.FieldNumber, Value: number(defaults.GetSeed()), More: true,
			Help: "What the sample is drawn with, so the same seed draws the same sample."},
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
				return p.hub.Fail("No screen here picks models. Name one as provider:model with /trajectory compress --model.")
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
						return p.hub.Fail("The budget and the size of a summary are whole numbers of tokens.")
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
					return p.hub.Fail("The sample is a percent, such as 10.")
				}
				o.Sample = percent
			}
			p.hub.Busy("Starting the compression…")
			f.SetBusy(true)
			return tui.Async(func() func() tea.Cmd {
				started, err := p.service.Compress(p.kit.Env.Ctx, &trajectoriesv1.CompressRequest{Profile: p.profile, Options: o})
				return func() tea.Cmd {
					f.SetBusy(false)
					if err != nil {
						return p.hub.Fail(tui.Reason(err))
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

// Stops a compression going on, or goes on with one that stopped, failed or was cut short
func (p *page) toggle(j *trajectoriesv1.Job) tea.Cmd {
	request := &trajectoriesv1.JobRequest{Profile: p.profile, Id: j.GetId()}
	switch j.GetState() {
	case "done":
		return p.hub.Done("The compression " + j.GetId() + " is done.")
	case "running":
		p.hub.Busy("Stopping it…")
		return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
			return p.service.Stop(p.kit.Env.Ctx, request)
		}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
			return tea.Batch(p.hub.Done(changed.GetMessage()), p.load(nil))
		})
	}
	p.hub.Busy("Going on with it…")
	return tui.Call(p.hub, func() (*trajectoriesv1.JobResponse, error) {
		return p.service.Continue(p.kit.Env.Ctx, request)
	}, func(*trajectoriesv1.JobResponse) tea.Cmd {
		return tea.Batch(p.hub.Done("Going on with the compression "+j.GetId()+"."), p.load(nil))
	})
}

// Forgets a compression that ended
func (p *page) forget(id string) tea.Cmd {
	p.hub.Busy("Forgetting it…")
	return tui.Call(p.hub, func() (*trajectoriesv1.ChangeResponse, error) {
		return p.service.Remove(p.kit.Env.Ctx, &trajectoriesv1.JobRequest{Profile: p.profile, Id: id})
	}, func(changed *trajectoriesv1.ChangeResponse) tea.Cmd {
		return tea.Batch(p.hub.PopTo(p.list), p.hub.Done(changed.GetMessage()), p.load(nil))
	})
}

// Lines of a compression as its page shows them: how far it got and, once it ended, its metrics
func metrics(j *trajectoriesv1.Job, t theme.Theme) []string {
	o := j.GetOptions()
	lines := []string{render.Group("Compression "+j.GetId(), t), stateWords(j.GetState(), t), "From " + o.GetInput()}
	if !o.GetDry() {
		lines = append(lines, "Into "+j.GetOutput(), "Summaries by "+cmp.Or(o.GetModel(), "the helper model of Trajectory summaries")+".")
	}
	lines = append(lines, fmt.Sprintf("%d of %d done: %d compressed, %d under the budget, %d failed, %d took too long; %d going now, %d "+
		"summaries asked.", j.GetDone(), j.GetTotal(), j.GetCompressed(), j.GetSkipped(), j.GetFailed(), j.GetTimeouts(), j.GetInFlight(),
		j.GetSummaries()))
	if j.GetReason() != "" {
		lines = append(lines, render.Warm(strs.Full(j.GetReason()), t))
	}
	m := j.GetMetrics()
	if m == nil {
		return lines
	}
	percent := func(f float64) string { return strconv.FormatFloat(f*100, 'f', 1, 64) + "%" }
	lines = append(lines, "", render.Group("Tokens", t),
		fmt.Sprintf("%s before, %s after, %s saved, %s of what they were.", strs.Thousands(m.GetTokensBefore()),
			strs.Thousands(m.GetTokensAfter()), strs.Thousands(m.GetTokensSaved()), percent(m.GetRatio())),
		"", render.Group("Turns", t),
		fmt.Sprintf("%s before, %s after, %s removed.", strs.Thousands(m.GetTurnsBefore()), strs.Thousands(m.GetTurnsAfter()),
			strs.Thousands(m.GetTurnsRemoved())),
		"", render.Group("Trajectories", t),
		fmt.Sprintf("%d in all: %d compressed, %d under the budget, %d still over it, %d failed.", m.GetTotal(), m.GetCompressed(),
			m.GetSkipped(), m.GetOverLimit(), m.GetFailed()))
	if m.GetCompressed() > 0 {
		lines = append(lines, "", render.Group("Of those compressed", t),
			fmt.Sprintf("On average %s of their tokens kept, %s tokens saved and %s turns removed.", percent(m.GetAverageRatio()),
				strs.Number(m.GetAverageSaved()), strs.Number(m.GetAverageRemoved())),
			fmt.Sprintf("Ratios from %s to %s, the middle %s; tokens saved from %s to %s, the middle %s.", percent(m.GetRatioMin()),
				percent(m.GetRatioMax()), percent(m.GetRatioMedian()), strs.Thousands(m.GetSavedMin()), strs.Thousands(m.GetSavedMax()),
				strs.Thousands(m.GetSavedMedian())))
	}
	lines = append(lines, "", render.Group("Summaries", t),
		fmt.Sprintf("%d asked, %d failed, %s came.", m.GetSummaries(), m.GetSummaryErrors(), percent(m.GetSuccessRate())),
		"Took "+strs.Span(time.Duration(m.GetDurationSeconds()*float64(time.Second)).Round(time.Second))+".")
	if j.GetMetricsFile() != "" {
		lines = append(lines, render.Dim("The metrics are in "+j.GetMetricsFile()+".", t))
	}
	return lines
}

// One compression with its metrics, read again while it goes on and the page is shown
func (p *page) sheet(id string) tea.Cmd {
	var job *trajectoriesv1.Job
	var sheet *cards.Page
	var read func() tea.Cmd
	read = func() tea.Cmd {
		return tui.Behind(func() func() tea.Cmd {
			got, err := p.service.Job(p.kit.Env.Ctx, &trajectoriesv1.JobRequest{Profile: p.profile, Id: id})
			return func() tea.Cmd {
				if err != nil {
					return p.hub.Fail(tui.Reason(err))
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
				return []string{render.Dim("Reading the compression…", p.kit.Env.Theme)}
			}
			var out []string
			for _, line := range metrics(job, p.kit.Env.Theme) {
				out = append(out, strings.Split(render.Wrap(line, max(w, 20)), "\n")...)
			}
			return out
		}})
	return tea.Batch(p.hub.Push(sheet), read())
}
