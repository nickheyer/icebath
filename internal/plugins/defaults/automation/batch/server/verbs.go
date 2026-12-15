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
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Maximum log lines included in chat and HTTP /batch show responses.
const chatLines = 12

// Verbs executes /batch subcommands for chat channels and the HTTP API.
type Verbs struct {
	batches *Batches
}

func NewVerbs(batches *Batches) *Verbs {
	return &Verbs{batches: batches}
}

// From identifies the caller profile and whether mutating subcommands are restricted.
type From struct {
	Config  *config.Config
	Limited bool
	// Session is the originating session ID, or empty if omitted by the client.
	Session string
}

// Help output for /batch.
const guide = "**/batch** - run a dataset of prompts, saving a trajectory for each row.\n" +
	"\n" +
	"  `list`                    List this profile's batches and their status\n" +
	"  `start <dataset> [name]`  Start a batch from a JSONL file with a prompt on each line\n" +
	"  `show <name>`             Show status, statistics and recent logs\n" +
	"  `rows <name> [state]`     Show rows: running, done, discarded, failed or stopped\n" +
	"  `stop <name>`             Stop a batch and keep completed rows\n" +
	"  `continue <name>`         Resume a batch without repeating completed rows\n" +
	"  `remove <name>`           Delete a batch, its files and row sessions\n" +
	"  `distributions`           List toolset sampling distributions\n" +
	"\n" +
	"Use /batch help <command> for syntax, or manage batches on the Batches screen."

// verb defines a /batch subcommand and its parsing metadata.
type verb struct {
	name, usage, help string
	flags, values     string
	reads             bool
	run               func(c *call) (string, error)
}

// call holds the parsed context and arguments for a /batch subcommand invocation.
type call struct {
	ctx  context.Context
	from From
	slash.Given
}

func (v *Verbs) verbs() []verb {
	return []verb{
		{name: "list", usage: "list", help: "List this profile's batches and their status", reads: true, run: v.list},
		{name: "start", usage: "start <dataset> [name] [--size N] [--workers N] [--distribution D] [--toolsets a,b] [--turns N] " +
			"[--provider P] [--model M] [--effort E] [--speed normal|slow|fast|ultrafast] [--instructions TEXT] [--prefill FILE] " +
			"[--samples N] [--timeout 10m] [--retries N] [--reasoning on|off] [--compress on|off]",
			help: "Start a batch from a JSONL file with a prompt object on each line",
			values: "size workers distribution toolsets turns provider model effort speed instructions prefill samples timeout retries " +
				"reasoning compress name", run: v.start},
		{name: "show", usage: "show <name>", help: "Show batch status, statistics and recent logs", reads: true, run: v.show},
		{name: "rows", usage: "rows <name> [running|done|discarded|failed|stopped]", help: "Show batch rows", reads: true, run: v.rows},
		{name: "stop", usage: "stop <name>", help: "Stop a batch and keep completed rows", run: v.stop},
		{name: "continue", usage: "continue <name>", help: "Resume a batch without repeating completed rows", run: v.resume},
		{name: "remove", usage: "remove <name>", help: "Delete a batch, its files and row sessions", run: v.remove},
		{name: "distributions", usage: "distributions", help: "List toolset sampling distributions", reads: true,
			run: v.distributions},
	}
}

// Run parses and executes a /batch command string.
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
		return "", fmt.Errorf("Unknown command: %s. Use /batch help to list commands.", strs.Typed(name))
	}
	verb := v.verbs()[i]
	if from.Limited && !verb.reads {
		return "", errors.New("You have read-only access to batches in this chat.")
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

// stateLabel formats a batch state for text output.
func stateLabel(record *Record) string {
	switch record.State {
	case Running:
		return "running"
	case Stopped:
		return "stopped"
	case Done:
		return "done"
	case Failed:
		return "failed"
	case Cut:
		return "interrupted"
	}
	return record.State
}

// line formats a single-line status summary for a batch.
func (v *Verbs) line(cfg *config.Config, record *Record) string {
	running := len(v.batches.Running(cfg, record.Name))
	out := fmt.Sprintf("**%s** %s: %d of %d rows done", record.Name, stateLabel(record), record.Done+record.Skipped, record.Total)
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
		return "No batches yet.", nil
	}
	lines := make([]string, len(records))
	for i, record := range records {
		lines[i] = v.line(c.from.Config, record)
	}
	return strings.Join(lines, "\n"), nil
}

// number parses a non-negative integer flag or returns fallback if omitted.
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

// switched parses a boolean flag (on/off) or returns fallback if omitted.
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
		return "", c.Wrong("Give the dataset, and optionally a batch name.")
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
	// Chat-started batches attribute rows to the sender and bind them to the originating session's chat permissions (Options.By, Options.Asked).
	if o.By = tools.AuthorOf(c.ctx); o.By != (tools.Author{}) {
		o.Asked = c.from.Session
	}
	if o.Name == "" {
		o.Name = v.batches.Unused(cfg, strings.TrimSuffix(filepath.Base(o.Dataset), filepath.Ext(o.Dataset)))
	}
	record, err := v.batches.Begin(cfg, o)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Started batch %s on %s. Check progress with /batch show %s, or on the Batches screen.", record.Name,
		fsx.Tilde(record.Dataset), record.Name), nil
}

func (v *Verbs) show(c *call) (string, error) {
	name, err := c.One("Provide a batch name.")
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
		lines = append(lines, fmt.Sprintf("Batch chunks: %d of %d finished.", record.BatchesDone, record.Batches))
	}
	lines = append(lines, "Started "+record.Started.Format(time.DateTime)+".")
	if !record.Ended.IsZero() {
		lines = append(lines, "Ended "+record.Ended.Format(time.DateTime)+".")
	}
	if record.Reason != "" {
		lines = append(lines, record.Reason)
	}
	u := record.Usage
	lines = append(lines, fmt.Sprintf("Tokens: %s in, %s out, %s cached, %s reasoning, across %s.", strs.Thousands(u.Input),
		strs.Thousands(u.Output), strs.Thousands(u.CacheRead), strs.Thousands(u.Reasoning), strs.Count(int(u.Calls), "model call")))
	if stats, ok := v.batches.Statistics(cfg, record); ok {
		if stats.Turns > 0 {
			lines = append(lines, fmt.Sprintf("Replies: %d, %s with reasoning.", stats.Turns, percentOf(stats.With, stats.Turns)))
		}
		for _, tool := range stats.Tools {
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
		lines = append(lines, "Compressing trajectories as "+record.Compression+": /trajectory show "+record.Compression)
	}
	if log := v.batches.Log(cfg, record); len(log) > 0 {
		lines = append(lines, "", "Recent log lines:")
		lines = append(lines, log[max(len(log)-chatLines, 0):]...)
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) rows(c *call) (string, error) {
	if len(c.Words) == 0 || len(c.Words) > 2 {
		return "", c.Wrong("Provide a batch name, and optionally a row state to filter by.")
	}
	state := ""
	if len(c.Words) == 2 {
		state = strings.ToLower(c.Words[1])
		if !slices.Contains([]string{rowRunning, rowDone, rowDiscarded, rowFailed, rowStopped}, state) {
			return "", c.Wrong("Row state must be running, done, discarded, failed, or stopped.")
		}
	}
	rows, total, err := v.batches.Rows(c.from.Config, c.Words[0], state, 0, 0)
	if err != nil {
		return "", err
	}
	if total == 0 {
		return "No rows recorded yet.", nil
	}
	lines := make([]string, 0, len(rows)+1)
	for _, row := range rows {
		line := fmt.Sprintf("%d %s: %s", row.Index, row.State, strs.Line(row.Prompt))
		if row.Error != "" {
			line += " (" + strs.Line(row.Error) + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) stop(c *call) (string, error) {
	name, err := c.One("Provide a batch name.")
	if err != nil {
		return "", err
	}
	return v.batches.Stop(c.from.Config, name)
}

func (v *Verbs) resume(c *call) (string, error) {
	name, err := c.One("Provide a batch name.")
	if err != nil {
		return "", err
	}
	record, err := v.batches.Continue(c.from.Config, name)
	if err != nil {
		return "", err
	}
	return "Resumed batch " + record.Name + ". Completed rows won't run again.", nil
}

func (v *Verbs) remove(c *call) (string, error) {
	name, err := c.One("Provide a batch name.")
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
			own = ", custom"
		}
		lines = append(lines, fmt.Sprintf("**%s**%s: %s. %s", d.Name, own, d.About, strings.Join(chances, ", ")))
	}
	return strings.Join(lines, "\n"), nil
}
