package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Rows a list of them in a session or a chat app shows at most
const chatRows = 50

// Lines of a batch's log its page in a session or a chat app shows
const chatLines = 12

// The words of /batch as the chat apps and the HTTP API run them: each verb on the batches of the profile, answered in text a person reads
type Verbs struct {
	batches *Batches
}

func NewVerbs(batches *Batches) *Verbs {
	return &Verbs{batches: batches}
}

// Who runs words of /batch: the settings of the profile they act as, and whether a chat app limits them to the verbs that read
type From struct {
	Config  *config.Config
	Limited bool
}

// What /batch help answers
const guide = "**/batch**: run the agent over a dataset of prompts, each row a run of its own, and keep every trajectory.\n" +
	"\n" +
	"  `list`                     The batches of the profile and how each stands\n" +
	"  `start <dataset> [name]`   Start a batch over a JSONL file whose every line has a prompt\n" +
	"  `show <name>`              How a batch stands, its statistics and the end of its log\n" +
	"  `rows <name> [state]`      Its rows: running, done, discarded, failed or stopped\n" +
	"  `stop <name>`              Stop a batch, the rows it finished kept\n" +
	"  `continue <name>`          Go on with a batch, the rows done not run again\n" +
	"  `remove <name>`            Remove a batch, its files and the sessions of its rows\n" +
	"  `distributions`            The toolset distributions a batch samples from\n" +
	"\n" +
	"`/batch help <verb>` shows what a verb takes. The Batches screen does all of it too."

// A verb of /batch: its name, what it takes, what it does, the options it takes, whether it only reads, and what it runs
type verb struct {
	name, usage, help string
	flags, values     string
	reads             bool
	run               func(c *call) (string, error)
}

// One run of a verb: the context, who runs it, and what it was given
type call struct {
	ctx  context.Context
	from From
	slash.Given
}

func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "list", usage: "list", help: "The batches of the profile and how each stands", reads: true, run: v.list},
		{name: "start", usage: "start <dataset> [name] [--size N] [--workers N] [--distribution D] [--toolsets a,b] [--turns N] " +
			"[--provider P] [--model M] [--effort E] [--speed normal|slow|fast|ultrafast] [--instructions TEXT] [--prefill FILE] " +
			"[--samples N] [--timeout 10m] [--retries N] [--reasoning on|off] [--compress on|off]",
			help: "Start a batch over a JSONL file whose every line is an object with a prompt",
			values: "size workers distribution toolsets turns provider model effort speed instructions prefill samples timeout retries " +
				"reasoning compress name", run: v.start},
		{name: "show", usage: "show <name>", help: "How a batch stands, its statistics and the end of its log", reads: true, run: v.show},
		{name: "rows", usage: "rows <name> [running|done|discarded|failed|stopped]", help: "The rows of a batch", reads: true, run: v.rows},
		{name: "stop", usage: "stop <name>", help: "Stop a batch, the rows it finished kept", run: v.stop},
		{name: "continue", usage: "continue <name>", help: "Go on with a batch, the rows done not run again", run: v.resume},
		{name: "remove", usage: "remove <name>", help: "Remove a batch, its files and the sessions of its rows", run: v.remove},
		{name: "distributions", usage: "distributions", help: "The toolset distributions a batch samples from", reads: true,
			run: v.distributions},
	}
}

// Runs the line as words of /batch: what they answered, or an error the person reads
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
					return "/batch " + verb.usage + "\n" + verb.help + ".", nil
				}
			}
		}
		return guide, nil
	}
	i := slices.IndexFunc(v.verbs(), func(verb verb) bool { return verb.name == name })
	if i < 0 {
		return "", fmt.Errorf("/batch has no verb %s. /batch help lists those it has.", strs.Typed(name))
	}
	verb := v.verbs()[i]
	if from.Limited && !verb.reads {
		return "", errors.New("This chat may only read the batches here, not change them.")
	}
	if slash.Asked(words[1:], 0) {
		return "/batch " + verb.usage + "\n" + verb.help + ".", nil
	}
	given, err := slash.Parse("batch", verb.name, verb.usage, slash.Options{Flags: verb.flags, Values: verb.values}, line, words[1:])
	if err != nil {
		return "", err
	}
	return verb.run(&call{ctx: ctx, from: from, Given: given})
}

// What a person calls the state of a batch
func stateWords(record *Record) string {
	switch record.State {
	case Running:
		return "going on"
	case Stopped:
		return "stopped"
	case Done:
		return "done"
	case Failed:
		return "failed"
	case Cut:
		return "cut short"
	}
	return record.State
}

// One line of how a batch stands
func (v *Verbs) line(cfg *config.Config, record *Record) string {
	running := len(v.batches.Running(cfg, record.Name))
	out := fmt.Sprintf("**%s** %s: %d of %d rows done", record.Name, stateWords(record), record.Done+record.Skipped, record.Total)
	if record.Discarded > 0 {
		out += fmt.Sprintf(", %d discarded", record.Discarded)
	}
	if record.Failed > 0 {
		out += fmt.Sprintf(", %d failed", record.Failed)
	}
	if running > 0 {
		out += fmt.Sprintf(", %d running", running)
	}
	return out + ", " + cost(record.Usage.Cost)
}

func (v *Verbs) list(c *call) (string, error) {
	records := v.batches.Records(c.from.Config)
	if len(records) == 0 {
		return "No batch yet. Start one with /batch start <dataset>, or on the Batches screen.", nil
	}
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = v.line(c.from.Config, record)
	}
	return strings.Join(lines, "\n"), nil
}

// Whole number of an option, the fallback when it was not given; a usage error for one that is no whole number
func (c *call) number(name string, fallback int) (int, error) {
	if !c.Has(name) {
		return fallback, nil
	}
	n, err := strconv.Atoi(c.Value(name))
	if err != nil || n < 0 {
		return 0, c.Wrong("--" + name + " takes a whole number, such as 10.")
	}
	return n, nil
}

// Whether an option says on, the fallback when it was not given; a usage error for one that says neither on nor off
func (c *call) switched(name string, fallback bool) (bool, error) {
	if !c.Has(name) {
		return fallback, nil
	}
	switch strings.ToLower(c.Value(name)) {
	case "on", "true", "yes", "1":
		return true, nil
	case "off", "false", "no", "0":
		return false, nil
	}
	return false, c.Wrong("--" + name + " takes on or off.")
}

func (v *Verbs) start(c *call) (string, error) {
	cfg := c.from.Config
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Name the dataset, and the batch when you want a name of your own.")
	}
	o := Defaults(cfg)
	o.Dataset = c.Words[0]
	o.Name = cmp.Or(c.Value("name"), strings.Join(c.Words[1:], ""))
	var err error
	if o.Size, err = c.number("size", o.Size); err != nil {
		return "", err
	}
	if o.Workers, err = c.number("workers", o.Workers); err != nil {
		return "", err
	}
	if o.Turns, err = c.number("turns", o.Turns); err != nil {
		return "", err
	}
	if o.Samples, err = c.number("samples", 0); err != nil {
		return "", err
	}
	if o.Retries, err = c.number("retries", o.Retries); err != nil {
		return "", err
	}
	if o.Reasoning, err = c.switched("reasoning", o.Reasoning); err != nil {
		return "", err
	}
	if o.Compress, err = c.switched("compress", o.Compress); err != nil {
		return "", err
	}
	if c.Has("timeout") {
		limit, ok := runner.Interval(c.Value("timeout"))
		if !ok {
			return "", c.Wrong("--timeout takes a length of time, such as 10m.")
		}
		o.Timeout = int(limit / time.Second)
	}
	o.Distribution = cmp.Or(c.Value("distribution"), o.Distribution)
	if c.Has("toolsets") {
		o.Restricted, o.Toolsets = true, []string{}
		for _, name := range strings.Split(c.Value("toolsets"), ",") {
			if name = strings.TrimSpace(name); name != "" {
				o.Toolsets = append(o.Toolsets, name)
			}
		}
	}
	o.Provider, o.Model, o.Effort, o.Speed = c.Value("provider"), c.Value("model"), c.Value("effort"), c.Value("speed")
	o.Instructions, o.Prefill = c.Value("instructions"), c.Value("prefill")
	if o.Name == "" {
		o.Name = v.batches.Unused(cfg, strings.TrimSuffix(filepath.Base(o.Dataset), filepath.Ext(o.Dataset)))
	}
	record, err := v.batches.Begin(cfg, o)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started the batch %s over %s. Follow it with /batch show %s, or on the Batches screen.", record.Name,
		fsx.Tilde(record.Dataset), record.Name), nil
}

func (v *Verbs) show(c *call) (string, error) {
	name, err := c.One("Name the batch.")
	if err != nil {
		return "", err
	}
	cfg := c.from.Config
	record, err := v.batches.Record(cfg, name)
	if err != nil {
		return "", err
	}
	lines := []string{v.line(cfg, record), "Dataset: " + fsx.Tilde(record.Dataset)}
	if record.Batches > 0 {
		lines = append(lines, fmt.Sprintf("Batches of rows: %d of %d ended.", record.BatchesDone, record.Batches))
	}
	lines = append(lines, "Started "+record.Started.Format(time.DateTime)+".")
	if !record.Ended.IsZero() {
		lines = append(lines, "Ended "+record.Ended.Format(time.DateTime)+".")
	}
	if record.Reason != "" {
		lines = append(lines, record.Reason)
	}
	u := record.Usage
	lines = append(lines, fmt.Sprintf("Tokens: %s in, %s out, %s cached, %s of reasoning, over %s.", strs.Thousands(u.Input),
		strs.Thousands(u.Output), strs.Thousands(u.CacheRead), strs.Thousands(u.Reasoning), strs.Count(int(u.Calls), "model call")))
	if stats, ok := v.batches.Statistics(cfg, record); ok {
		if stats.Turns > 0 {
			lines = append(lines, fmt.Sprintf("Replies: %d, %s with reasoning.", stats.Turns, percentOf(stats.With, stats.Turns)))
		}
		for i, tool := range stats.Tools {
			if i == 8 {
				lines = append(lines, fmt.Sprintf("And %s more.", strs.Count(len(stats.Tools)-8, "tool")))
				break
			}
			lines = append(lines, fmt.Sprintf("  %s: %s, %s%% succeeded", tool.Name, strs.Count(tool.Count, "call"),
				strs.Number(tool.SuccessRate)))
		}
	}
	if record.Trajectories != "" {
		lines = append(lines, "Trajectories: "+fsx.Tilde(record.Trajectories))
	}
	switch {
	case record.Compressed != "":
		lines = append(lines, "Compressed: "+fsx.Tilde(record.Compressed))
	case record.Compression != "":
		lines = append(lines, "Its trajectories are compressed as "+record.Compression+": /trajectory show "+record.Compression)
	}
	if log := v.batches.Log(cfg, record); len(log) > 0 {
		lines = append(lines, "", "Its log ends:")
		lines = append(lines, log[max(len(log)-chatLines, 0):]...)
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) rows(c *call) (string, error) {
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Name the batch, and the state of its rows when you want only those.")
	}
	state := ""
	if len(c.Words) == 2 {
		state = strings.ToLower(c.Words[1])
		if !slices.Contains([]string{rowRunning, rowDone, rowDiscarded, rowFailed, rowStopped}, state) {
			return "", c.Wrong("A row is running, done, discarded, failed or stopped.")
		}
	}
	rows, total, err := v.batches.Rows(c.from.Config, c.Words[0], state, 0, chatRows)
	if err != nil {
		return "", err
	}
	if total == 0 {
		return "No row of the batch is there yet.", nil
	}
	lines := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		line := fmt.Sprintf("%d %s: %s", row.Index, row.State, strs.Clip(row.Prompt, 60))
		if row.Error != "" {
			line += " (" + strs.Clip(row.Error, 80) + ")"
		}
		lines = append(lines, line)
	}
	if total > len(rows) {
		lines = append(lines, fmt.Sprintf("And %d more. The Batches screen lists them all.", total-len(rows)))
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) stop(c *call) (string, error) {
	name, err := c.One("Name the batch.")
	if err != nil {
		return "", err
	}
	return v.batches.Stop(c.from.Config, name)
}

func (v *Verbs) resume(c *call) (string, error) {
	name, err := c.One("Name the batch.")
	if err != nil {
		return "", err
	}
	record, err := v.batches.Continue(c.from.Config, name)
	if err != nil {
		return "", err
	}
	return "Going on with the batch " + record.Name + ". Its rows done are not run again.", nil
}

func (v *Verbs) remove(c *call) (string, error) {
	name, err := c.One("Name the batch.")
	if err != nil {
		return "", err
	}
	return v.batches.Remove(c.ctx, c.from.Config, name)
}

func (v *Verbs) distributions(c *call) (string, error) {
	var lines []string
	for _, d := range Distributions(c.from.Config) {
		chances := make([]string, len(d.Chances))
		for i, chance := range d.Chances {
			chances[i] = fmt.Sprintf("%s %d%%", chance.Entry, chance.Percent)
		}
		own := ""
		if d.Own {
			own = ", yours"
		}
		lines = append(lines, fmt.Sprintf("**%s**%s: %s. %s", d.Name, own, d.About, strings.Join(chances, ", ")))
	}
	return strings.Join(lines, "\n"), nil
}
