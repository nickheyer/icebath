package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/trajectories"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words of /trajectory as the chat apps run them: the files of trajectories of the profile, saving sessions on and off, an upload,
// and the compressions, answered in text a person reads
type Verbs struct {
	trajectories *trajectories.Trajectories
}

// Who runs words of /trajectory: the settings of the profile they act as, and whether a chat app limits them to the verbs that read
type From struct {
	Config  *config.Config
	Limited bool
}

// What /trajectory help answers
const guide = "**/trajectory**: sessions kept as the trajectories training tools read, and their compression to a token budget.\n" +
	"\n" +
	"  `list`                      The files of trajectories of the profile\n" +
	"  `save on|off`               Save every session's trajectory as each reply ends, or stop\n" +
	"  `upload <file> [--public]`  Send a file to your Hugging Face dataset of trajectories\n" +
	"  `compress <file or folder>` Shrink trajectories to the token budget\n" +
	"  `jobs`                      The compressions and how each stands\n" +
	"  `show <id>`                 A compression with its metrics\n" +
	"  `stop <id>`, `continue <id>`, `remove <id>`\n" +
	"\n" +
	"`/trajectory help <verb>` shows what a verb takes. The Trajectories screen does all of it too, and /save trajectory saves this session."

type verb struct {
	name, usage, help string
	flags, values     string
	reads             bool
	run               func(c *call) (string, error)
}

type call struct {
	ctx  context.Context
	from From
	slash.Given
}

func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "list", usage: "list", help: "The files of trajectories of the profile", reads: true, run: v.list},
		{name: "save", usage: "save on|off", help: "Save every session's trajectory as each reply ends, or stop", run: v.save},
		{name: "upload", usage: "upload <file> [--public]", help: "Send a file of trajectories to your Hugging Face dataset of trajectories",
			flags: "public", run: v.upload},
		{name: "compress", usage: "compress <file or folder> [--output P] [--target N] [--summary N] [--tokenizer T] " +
			"[--model provider:model] [--sample PERCENT] [--seed N] [--dry]",
			help: "Shrink trajectories to the token budget, a helper model summarizing the middle of each that runs over: the model named, " +
				"else that of Trajectory summaries under Helper models",
			flags: "dry", values: "output target summary tokenizer model sample seed", run: v.compress},
		{name: "jobs", usage: "jobs", help: "The compressions and how each stands", reads: true, run: v.jobs},
		{name: "show", usage: "show <id>", help: "A compression with its metrics", reads: true, run: v.show},
		{name: "stop", usage: "stop <id>", help: "Stop a compression, the trajectories it finished kept", run: v.stop},
		{name: "continue", usage: "continue <id>", help: "Go on with a compression, those it finished not compressed again", run: v.resume},
		{name: "remove", usage: "remove <id>", help: "Forget a compression that ended, what it wrote kept", run: v.remove},
	}
}

// Runs the line as words of /trajectory: what they answered, or an error the person reads
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) == 0 {
		return v.list(&call{ctx: ctx, from: from})
	}
	name := strings.ToLower(words[0].Text)
	if slash.Helping(name) {
		if len(words) > 1 {
			for _, verb := range v.verbs() {
				if verb.name == strings.ToLower(words[1].Text) {
					return "/trajectory " + verb.usage + "\n" + verb.help + ".", nil
				}
			}
		}
		return guide, nil
	}
	i := slices.IndexFunc(v.verbs(), func(verb verb) bool { return verb.name == name })
	if i < 0 {
		return "", fmt.Errorf("/trajectory has no verb %s. /trajectory help lists those it has.", strs.Typed(name))
	}
	verb := v.verbs()[i]
	if from.Limited && !verb.reads {
		return "", errors.New("This chat may only read the trajectories here, not change them.")
	}
	if slash.Asked(words[1:], 0) {
		return "/trajectory " + verb.usage + "\n" + verb.help + ".", nil
	}
	given, err := slash.Parse("trajectory", verb.name, verb.usage, slash.Options{Flags: verb.flags, Values: verb.values}, line, words[1:])
	if err != nil {
		return "", err
	}
	return verb.run(&call{ctx: ctx, from: from, Given: given})
}

func (v *Verbs) list(c *call) (string, error) {
	cfg := c.from.Config
	saving := "Sessions are not saved as trajectories. /trajectory save on saves them."
	if trajectories.Saving(cfg) {
		saving = "Every session's trajectory is saved as each reply ends, in " + fsx.Tilde(trajectories.Folder(cfg)) + "."
	}
	lines := []string{saving}
	files := v.trajectories.Kept(cfg)
	if len(files) == 0 {
		return strings.Join(append(lines, "No file of trajectories yet."), "\n"), nil
	}
	for _, file := range files {
		listed, ok := trajectories.List(file)
		if !ok {
			continue
		}
		lines = append(lines, fmt.Sprintf("**%s**: %s, %s, %s", listed.Title, strs.Count(int(listed.Lines), "trajectory"),
			strs.Size(float64(listed.Size)), fsx.Tilde(listed.Path)))
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) save(c *call) (string, error) {
	word, err := c.One("Say on or off.")
	if err != nil {
		return "", err
	}
	switch strings.ToLower(word) {
	case "on":
		return save(c.from.Config, true)
	case "off":
		return save(c.from.Config, false)
	}
	return "", c.Wrong("Say on or off.")
}

func (v *Verbs) upload(c *call) (string, error) {
	path, err := c.One("Name the file of trajectories to send.")
	if err != nil {
		return "", err
	}
	said, _, err := v.trajectories.Upload(c.ctx, c.from.Config, path, c.Has("public"), "")
	return said, err
}

// Whole number of an option, none when it was not given; a usage error for one that is no whole number
func (c *call) number(name string) (int64, error) {
	if !c.Has(name) {
		return 0, nil
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(c.Value(name), "_", ""), 10, 64)
	if err != nil {
		return 0, c.Wrong("--" + name + " takes a whole number.")
	}
	return n, nil
}

func (v *Verbs) compress(c *call) (string, error) {
	input, err := c.One("Name the file or the folder of trajectories to compress.")
	if err != nil {
		return "", err
	}
	o := trajectories.Options{Input: input, Output: c.Value("output"), Tokenizer: c.Value("tokenizer"), Model: c.Value("model"),
		Dry: c.Has("dry")}
	target, err := c.number("target")
	if err != nil {
		return "", err
	}
	summary, err := c.number("summary")
	if err != nil {
		return "", err
	}
	seed, err := c.number("seed")
	if err != nil {
		return "", err
	}
	o.Target, o.Summary, o.Seed = int(target), int(summary), seed
	if c.Has("sample") {
		percent, err := strconv.ParseFloat(strings.TrimSuffix(c.Value("sample"), "%"), 64)
		if err != nil {
			return "", c.Wrong("--sample takes a percent, such as 10.")
		}
		o.Sample = percent
	}
	job, err := v.trajectories.Compress(c.from.Config, o)
	if err != nil {
		return "", err
	}
	verb := "Compressing"
	if job.Dry {
		verb = "Planning a compression of"
	}
	return fmt.Sprintf("%s %s as %s. Follow it with /trajectory show %s, or on the Trajectories screen.", verb, fsx.Tilde(job.Input),
		job.ID, job.ID), nil
}

// One line of how a compression stands
func line(job *trajectories.Job) string {
	out := fmt.Sprintf("**%s** %s: %d of %d done, %d compressed, %d under the budget", job.ID, job.State, job.Done, job.Total,
		job.Compressed, job.Skipped)
	if job.Failed > 0 {
		out += fmt.Sprintf(", %d failed", job.Failed)
	}
	if job.Dry {
		out += ", planned only"
	}
	return out + ". " + fsx.Tilde(job.Input)
}

func (v *Verbs) jobs(c *call) (string, error) {
	jobs := v.trajectories.Jobs(c.from.Config)
	if len(jobs) == 0 {
		return "No compression yet. Start one with /trajectory compress <file or folder>.", nil
	}
	lines := make([]string, len(jobs))
	for i, job := range jobs {
		lines[i] = line(job)
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) show(c *call) (string, error) {
	id, err := c.One("Name the compression by its id.")
	if err != nil {
		return "", err
	}
	job, err := v.trajectories.Job(c.from.Config, id)
	if err != nil {
		return "", err
	}
	lines := []string{line(job), "Started " + job.Started.Format(time.DateTime) + "."}
	if job.Reason != "" {
		lines = append(lines, job.Reason)
	}
	if !job.Dry {
		lines = append(lines, "Output: "+fsx.Tilde(job.Output))
		if job.Model != "" {
			lines = append(lines, "Summaries by "+job.Model+".")
		}
	}
	if a := job.Totals; a != nil {
		lines = append(lines, fmt.Sprintf("Tokens: %s before, %s after, %s saved.", strs.Thousands(a.TokensBefore), strs.Thousands(a.TokensAfter),
			strs.Thousands(a.TokensSaved)),
			fmt.Sprintf("Turns: %s before, %s after.", strs.Thousands(a.TurnsBefore), strs.Thousands(a.TurnsAfter)),
			fmt.Sprintf("Summaries: %d asked, %d failed.", a.Calls, a.Errors))
	}
	if job.MetricsFile != "" {
		lines = append(lines, "Metrics: "+fsx.Tilde(job.MetricsFile))
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) stop(c *call) (string, error) {
	id, err := c.One("Name the compression by its id.")
	if err != nil {
		return "", err
	}
	return v.trajectories.Stop(c.from.Config, id)
}

func (v *Verbs) resume(c *call) (string, error) {
	id, err := c.One("Name the compression by its id.")
	if err != nil {
		return "", err
	}
	job, err := v.trajectories.Continue(c.from.Config, id)
	if err != nil {
		return "", err
	}
	return "Going on with the compression " + job.ID + ". The trajectories it finished are not compressed again.", nil
}

func (v *Verbs) remove(c *call) (string, error) {
	id, err := c.One("Name the compression by its id.")
	if err != nil {
		return "", err
	}
	return v.trajectories.Remove(c.from.Config, id)
}
