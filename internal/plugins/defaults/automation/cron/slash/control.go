package slash

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/cron/server"
	"github.com/lotekrelay/icebath/v2/internal/runner"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// control handles the /cron verbs that manage single jobs and the scheduler: creating, editing, running and removing jobs,
// their notepads and run history, and checking, reporting on, and diagnosing the scheduler. It reports false for a verb it does not
// handle.
func (c commands) control(ctx context.Context, call *slash.Call, cfg *config.Config, verb, rest string) (string, bool, error) {
	var out string
	var err error
	switch strings.ToLower(verb) {
	case "tick":
		var started int
		if started, err = c.scheduler.Tick(ctx, cfg); err == nil {
			out = server.TickWords(started)
		}
	case "status":
		out, err = c.status(ctx, cfg)
	case "doctor":
		out, err = c.doctor(cfg)
	case "run":
		out, err = c.runNow(ctx, call, cfg, rest)
	case "remove", "rm", "delete":
		if rest == "" {
			return "", true, errors.New("Usage: /cron remove <job>. Run /cron list to see job IDs.")
		}
		var job *server.Job
		if job, err = c.scheduler.Remove(ctx, cfg, rest); err == nil {
			out = "Removed " + job.Title() + " (" + job.ID + ")."
		}
	case "notepad", "notes":
		out, err = c.notepad(ctx, cfg, rest)
	case "runs", "history":
		out, err = c.history(ctx, cfg, rest)
	case "outputs", "output":
		out, err = c.outputs(ctx, cfg, rest)
	case "inbox":
		out, err = c.inbox(ctx, cfg, rest)
	case "create", "add":
		out, err = c.create(ctx, call, cfg, rest)
	case "edit":
		out, err = c.edit(ctx, call, cfg, rest)
	default:
		return "", false, nil
	}
	return out, true, err
}

// chatter returns the chat user who sent the command and their chat app's tool surface, or nil for the local user or a client: a job
// they save keeps to their limits there (server.Job.Author).
func chatter(ctx context.Context, call *slash.Call) (*tools.Author, string) {
	author := tools.AuthorOf(ctx)
	if author.ID == "" {
		return nil, ""
	}
	return &author, call.Platform
}

// status reports whether the profile's jobs are being scheduled.
func (c commands) status(ctx context.Context, cfg *config.Config) (string, error) {
	standing, err := c.scheduler.Status(ctx, cfg)
	if err != nil {
		return "", err
	}
	return strings.Join(slices.DeleteFunc(standing.Lines, func(line string) bool { return line == "" }), "\n"), nil
}

// doctor lists the health problems of the profile's jobs.
func (c commands) doctor(cfg *config.Config) (string, error) {
	found, checked, err := c.scheduler.Diagnose(cfg)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		if checked == 0 {
			return "The job doctor found no problems. No jobs are configured.", nil
		}
		return "The job doctor found no problems. Checked " + strs.Count(checked, "job") + ".", nil
	}
	byJob := map[string][]server.Issue{}
	var order []string
	for _, issue := range found {
		if _, seen := byJob[issue.Job]; !seen {
			order = append(order, issue.Job)
		}
		byJob[issue.Job] = append(byJob[issue.Job], issue)
	}
	lines := []string{fmt.Sprintf("The job doctor found %s across %s:", strs.Count(len(found), "problem"), strs.Count(len(order), "job")), ""}
	for _, id := range order {
		listed := byJob[id]
		lines = append(lines, listed[0].Name+" ("+id+")")
		for _, issue := range listed {
			line := "  - " + issue.Problem
			if issue.Detail != "" {
				line += ": " + issue.Detail
			}
			lines = append(lines, line)
			if issue.Fix != "" {
				lines = append(lines, "    "+issue.Fix)
			}
		}
	}
	return strings.Join(append(lines, "", "Fix the problems above, then run /cron doctor again."), "\n"), nil
}

// runNow starts a run of a job now, with optional one-time context after the job reference.
func (c commands) runNow(ctx context.Context, call *slash.Call, cfg *config.Config, rest string) (string, error) {
	ref, extra, _ := strings.Cut(rest, " ")
	if ref == "" {
		return "", errors.New("Usage: /cron run <job> [context for this run]. Run /cron list to see job IDs.")
	}
	job, err := c.scheduler.Job(ctx, cfg, ref)
	if err != nil {
		return "", err
	}
	author, place := chatter(ctx, call)
	err = c.scheduler.FireReporting(ctx, cfg, job.ID, strings.TrimSpace(extra), call.SessionID, author, place, call.SessionID)
	switch {
	case errors.Is(err, server.Queued):
		return job.Name + " is already running, so this run is queued and starts as soon as the current run ends.", nil
	case err != nil:
		return "", err
	}
	said := "Started a run of " + job.Name + ". Its result goes to its delivery target"
	if call.SessionID != "" {
		said += ", and a short report of how it went is added to this chat when it finishes"
	}
	return said + ".", nil
}

// notepad lists, reads, sets or deletes entries of a job's notepad, which persists across its runs.
func (c commands) notepad(ctx context.Context, cfg *config.Config, rest string) (string, error) {
	const usage = "Usage: /cron notepad <job> [list | get <key> | set <key> <value> | delete <key> | rename <key> <new key>]."
	words := strings.Fields(rest)
	if len(words) == 0 {
		return "", errors.New(usage)
	}
	job, err := c.scheduler.Job(ctx, cfg, words[0])
	if err != nil {
		return "", err
	}
	action := "list"
	if len(words) > 1 {
		action = strings.ToLower(words[1])
	}
	switch action {
	case "list":
		entries, err := c.scheduler.Entries(ctx, cfg, job.ID)
		if err != nil {
			return "", err
		}
		if len(entries) == 0 {
			return "The notepad of " + job.Name + " is empty.", nil
		}
		lines := []string{"Notepad of " + job.Name + ":"}
		for _, key := range slices.Sorted(maps.Keys(entries)) {
			line := "  " + key + " = " + entries[key].Value
			if !entries[key].Updated.IsZero() {
				line += "  (updated " + entries[key].Updated.Local().Format(time.DateTime) + ")"
			}
			lines = append(lines, line)
		}
		return strings.Join(lines, "\n"), nil
	case "get", "set", "delete":
		if len(words) < 3 || action == "set" && len(words) < 4 {
			return "", errors.New(usage)
		}
	case "rename":
		if len(words) != 4 {
			return "", errors.New(usage)
		}
		if err := c.scheduler.Rename(ctx, cfg, job.ID, words[2], words[3], ""); err != nil {
			return "", err
		}
		return "Renamed notepad key " + words[2] + " of " + job.Name + " to " + words[3] + ".", nil
	default:
		return "", errors.New(usage)
	}
	key := words[2]
	entries, err := c.scheduler.Entries(ctx, cfg, job.ID)
	if err != nil {
		return "", err
	}
	entry, found := entries[key]
	switch action {
	case "get":
		if !found {
			return "The notepad of " + job.Name + " has no key " + key + ".", nil
		}
		return entry.Value, nil
	case "delete":
		if !found {
			return "The notepad of " + job.Name + " has no key " + key + ".", nil
		}
		if err := c.scheduler.Note(ctx, cfg, job.ID, key, ""); err != nil {
			return "", err
		}
		return "Deleted notepad key " + key + " of " + job.Name + ".", nil
	}
	// The value is everything after the third token (<job> set <key>), spaces kept.
	value := strings.TrimSpace(afterTokens(rest, 3))
	if err := c.scheduler.Note(ctx, cfg, job.ID, key, value); err != nil {
		return "", err
	}
	return "Set notepad key " + key + " of " + job.Name + ".", nil
}

// afterTokens returns text after skipping n whitespace-delimited tokens matching strings.Fields boundaries.
func afterTokens(text string, n int) string {
	i := 0
	for range n {
		for i < len(text) {
			r, size := utf8.DecodeRuneInString(text[i:])
			if !unicode.IsSpace(r) {
				break
			}
			i += size
		}
		for i < len(text) {
			r, size := utf8.DecodeRuneInString(text[i:])
			if unicode.IsSpace(r) {
				break
			}
			i += size
		}
	}
	return text[i:]
}

// historyMost caps the runs /cron runs lists.
const historyMost = 100

// history lists a job's recent runs and deliveries from the run ledger, newest first.
func (c commands) history(ctx context.Context, cfg *config.Config, rest string) (string, error) {
	words := strings.Fields(rest)
	if len(words) == 0 {
		return "", errors.New("Usage: /cron runs <job> [count]. Run /cron list to see job IDs.")
	}
	job, err := c.scheduler.Job(ctx, cfg, words[0])
	if err != nil {
		return "", err
	}
	limit := 20
	if len(words) > 1 {
		if limit, err = strconv.Atoi(words[1]); err != nil || limit < 1 {
			return "", errors.New("The count must be a whole number of runs, such as 20.")
		}
	}
	attempts, err := c.scheduler.History(cfg, job.ID, min(limit, historyMost))
	if err != nil {
		return "", err
	}
	if len(attempts) == 0 {
		return job.Name + " has no recorded runs yet.", nil
	}
	lines := []string{"Recent runs of " + job.Name + ", newest first:"}
	for _, a := range attempts {
		at := a.Started.Local().Format(time.DateTime)
		if a.Started.IsZero() {
			at = a.Claimed.Local().Format(time.DateTime)
		}
		line := "  " + at + "  " + attemptWords(a)
		if !a.Scheduled.IsZero() && a.Kind == runner.KindRun {
			line += ", scheduled for " + a.Scheduled.Local().Format(time.DateTime)
		}
		if a.Error != "" {
			line += ": " + strs.Line(a.Error)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n"), nil
}

// How many saved outputs /cron outputs lists, and how many characters of one it shows.
const (
	outputsShown = 20
	outputShown  = 8000
)

// outputs lists a job's saved run outputs, newest first, or shows the one at a 1-based position of that list.
func (c commands) outputs(ctx context.Context, cfg *config.Config, rest string) (string, error) {
	const usage = "Usage: /cron outputs <job> [number]. Run /cron list to see job IDs."
	words := strings.Fields(rest)
	if len(words) == 0 || len(words) > 2 {
		return "", errors.New(usage)
	}
	job, err := c.scheduler.Job(ctx, cfg, words[0])
	if err != nil {
		return "", err
	}
	saved, err := c.scheduler.Outputs(cfg, job.ID)
	if err != nil {
		return "", err
	}
	if len(saved) == 0 {
		return job.Name + " has no saved output yet.", nil
	}
	if len(words) == 1 {
		lines := []string{"Saved outputs of " + job.Name + ", newest first:"}
		for i, output := range saved[:min(len(saved), outputsShown)] {
			lines = append(lines, fmt.Sprintf("  %d. %s, %s", i+1, output.At.Local().Format(time.DateTime), strs.Bytes(output.Size)))
		}
		if more := len(saved) - outputsShown; more > 0 {
			lines = append(lines, "  and "+strs.Count(more, "older output"))
		}
		return strings.Join(append(lines, "", "/cron outputs "+job.ID+" <number> shows one."), "\n"), nil
	}
	n, err := strconv.Atoi(words[1])
	if err != nil || n < 1 || n > len(saved) {
		return "", fmt.Errorf("The number must be from 1 to %d, the way /cron outputs %s lists them.", len(saved), job.ID)
	}
	data, err := os.ReadFile(saved[n-1].Path)
	if err != nil {
		return "", fmt.Errorf("Output %d of %s could not be read. %s", n, job.Name, strs.Full(err.Error()))
	}
	text := strings.TrimSpace(strings.ToValidUTF8(string(data), "�"))
	if utf8.RuneCountInString(text) > outputShown {
		text = strs.Head(text, outputShown) + "\n\n(Cut short. The whole output is " + saved[n-1].Path + ".)"
	}
	return text, nil
}

// inboxShown is how many inbox items /cron inbox lists when it is given no count.
const inboxShown = 20

// inbox lists the profile inbox, newest first, or marks the item of a run session read or unread.
func (c commands) inbox(ctx context.Context, cfg *config.Config, rest string) (string, error) {
	const usage = "Usage: /cron inbox [count | read <session> | unread <session>]."
	words := strings.Fields(rest)
	if len(words) > 0 && (strings.EqualFold(words[0], "read") || strings.EqualFold(words[0], "unread")) {
		if len(words) != 2 {
			return "", errors.New(usage)
		}
		read := strings.EqualFold(words[0], "read")
		item, err := c.scheduler.MarkInbox(ctx, cfg, words[1], read)
		switch {
		case errors.Is(err, server.ErrNoInboxItem):
			return "", fmt.Errorf("Session %s is not in the inbox. Run /cron inbox to list the inbox.", words[1])
		case err != nil:
			return "", err
		}
		state := "unread"
		if read {
			state = "read"
		}
		return "Marked the result of " + strs.Filled(item.JobName, item.Session) + " " + state + ".", nil
	}
	limit := inboxShown
	switch len(words) {
	case 0:
	case 1:
		n, err := strconv.Atoi(words[0])
		if err != nil || n < 1 {
			return "", errors.New(usage)
		}
		limit = n
	default:
		return "", errors.New(usage)
	}
	page, err := c.scheduler.Inbox(ctx, cfg, limit)
	if err != nil {
		return "", err
	}
	if len(page.Items) == 0 {
		return "The inbox is empty. Jobs that deliver to inbox file their results here.", nil
	}
	lines := []string{"Inbox, newest first, with " + strs.Count(page.Unread, "unread result") + ":", ""}
	for _, item := range page.Items {
		state := "read"
		switch {
		case item.Running:
			state = "still replying"
		case item.Unread():
			state = "unread"
		}
		if item.Failure {
			state += ", a failure notice"
		}
		lines = append(lines, "  "+item.Delivered.Local().Format(time.DateTime)+"  "+strs.Filled(item.JobName, item.Job, item.Session)+" ("+
			state+"), session "+item.Session+": "+item.Preview)
	}
	return strings.Join(append(lines, "", "/cron inbox read <session> marks a result read."), "\n"), nil
}

// attemptWords names a ledger attempt's kind and outcome in plain words.
func attemptWords(a runner.Attempt) string {
	if a.Kind == runner.KindDelivery {
		outcome := strs.Filled(a.Outcome, a.Status)
		switch a.Status {
		case runner.AttemptCompleted:
			outcome = "delivered"
		case runner.AttemptUnknown:
			outcome = "delivery outcome unknown, so it was not sent again"
		case runner.AttemptFailed:
			outcome = "not delivered"
		case runner.AttemptClaimed:
			outcome = "delivering"
		}
		return "delivery to " + a.Address + ": " + outcome
	}
	switch a.Status {
	case runner.AttemptCompleted:
		return "run finished"
	case runner.AttemptFailed:
		return "run failed"
	case runner.AttemptCancelled:
		return "run canceled"
	case runner.AttemptInterrupted:
		return "run interrupted"
	case runner.AttemptMissed:
		return "missed"
	case runner.AttemptRunning, runner.AttemptClaimed:
		return "running"
	}
	return "run " + a.Status
}

// createUsage is the syntax of /cron create.
const createUsage = "Usage: /cron create <schedule> <prompt> [name=<name>] [deliver=<target>] [repeat=<count>] [skills=<a,b>] " +
	"[script=<path>] [workdir=<folder>] [timezone=<zone>] [paused=yes], and any other key /cron edit takes. Quote a schedule with " +
	"spaces, such as \"every 2h\"."

// create makes a job from a schedule, a prompt, and key=value options. A job made in a chat delivers its results back to that chat unless
// it names another target.
func (c commands) create(ctx context.Context, call *slash.Call, cfg *config.Config, rest string) (string, error) {
	positional, options, err := split(rest)
	if err != nil {
		return "", err
	}
	if len(positional) < 2 {
		if len(positional) == 1 && options["script"] != nil {
			positional = append(positional, "")
		} else {
			return "", errors.New(createUsage)
		}
	}
	schedule, prompt := positional[0], strings.Join(positional[1:], " ")
	spec := server.Spec{Schedule: &schedule, Prompt: &prompt}
	if call.SessionID != "" {
		spec.Origin = &runner.Origin{Session: call.SessionID}
	}
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return "", err
	}
	if err := fill(&spec, options, nil, jobs); err != nil {
		return "", err
	}
	spec.Author, spec.Place = chatter(ctx, call)
	job, err := c.scheduler.Create(ctx, cfg, spec)
	if err != nil {
		return "", err
	}
	lines := []string{"Created " + job.Title() + " (" + job.ID + "): " + job.Schedule.Display + "."}
	if job.Enabled && !job.NextRunAt.IsZero() {
		lines = append(lines, "Next run: "+job.NextRunAt.Local().Format(time.DateTime)+".")
	}
	asked := ""
	if options["deliver"] != nil {
		asked = *options["deliver"]
	}
	return strings.Join(append(lines, c.scheduler.Notices(cfg, job, asked, true)...), "\n"), nil
}

// editUsage is the syntax of /cron edit.
const editUsage = "Usage: /cron edit <job> key=value ..., with keys schedule, prompt, name, deliver, failure_deliver, repeat, skills, " +
	"+skill, -skill, script, interpreter, workdir, timezone, model, provider, effort, speed, pinned, grace, limit, catch_up, wrap, " +
	"mirror, monitor, continuity, reads, no_agent, attach, paused, paused_reason, toolsets, writable, triage, triage_threshold and " +
	"triage_format. An empty value clears a key, such as skills=. toolsets takes names, none for no toolsets, or default. reads takes " +
	"the jobs whose latest answers each run reads, by ID or name."

// edit changes a job's settings from key=value options.
func (c commands) edit(ctx context.Context, call *slash.Call, cfg *config.Config, rest string) (string, error) {
	positional, options, err := split(rest)
	if err != nil {
		return "", err
	}
	if len(positional) != 1 || len(options) == 0 {
		return "", errors.New(editUsage)
	}
	jobs, err := c.scheduler.List(cfg)
	if err != nil {
		return "", err
	}
	found, err := server.Find(jobs, positional[0])
	if err != nil {
		return "", err
	}
	var spec server.Spec
	if err := fill(&spec, options, found, jobs); err != nil {
		return "", err
	}
	spec.Author, spec.Place = chatter(ctx, call)
	job, err := c.scheduler.Edit(ctx, cfg, found.ID, spec)
	if err != nil {
		return "", err
	}
	line := "Updated " + job.Title() + " (" + job.ID + "): " + job.Schedule.Display
	if len(job.Skills) > 0 {
		line += ", skills " + strs.And(job.Skills)
	}
	return line + ".", nil
}

// keys lists the options /cron create and /cron edit accept.
var keys = []string{"schedule", "prompt", "name", "deliver", "failure_deliver", "repeat", "skills", "+skill", "-skill", "script", "workdir",
	"timezone", "model", "provider", "effort", "grace", "catch_up", "wrap", "monitor", "continuity", "no_agent", "interpreter", "paused",
	"paused_reason", "limit", "speed", "attach", "mirror", "pinned", "toolsets", "writable", "reads", "triage", "triage_threshold",
	"triage_format"}

// split separates slash arguments into positional words and key=value options, refusing unknown keys.
func split(line string) ([]string, map[string]*string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return nil, nil, err
	}
	var positional []string
	options := map[string]*string{}
	for _, word := range words {
		key, value, found := strings.Cut(word.Text, "=")
		if !found || strings.ContainsAny(key, " \t") {
			positional = append(positional, word.Text)
			continue
		}
		key = strings.ToLower(key)
		if !slices.Contains(keys, key) {
			if len(positional) > 0 && len(options) == 0 {
				// A prompt may contain "=", such as "report x=1", and only known keys are options.
				positional = append(positional, word.Text)
				continue
			}
			return nil, nil, fmt.Errorf("Unknown option %s. Known options: %s.", key, strings.Join(keys, ", "))
		}
		options[key] = &value
	}
	return positional, options, nil
}

// fill applies key=value options to spec. job is the job being edited, or nil when creating, and jobs are the profile's jobs, which the
// reads option names.
func fill(spec *server.Spec, options map[string]*string, job *server.Job, jobs []*server.Job) error {
	for key, value := range options {
		text := strings.TrimSpace(*value)
		switch key {
		case "schedule":
			spec.Schedule = &text
		case "prompt":
			spec.Prompt = &text
		case "name":
			spec.Name = &text
		case "deliver":
			spec.Deliver = &text
		case "failure_deliver":
			spec.FailureDeliver = &text
		case "script":
			spec.Script = &text
		case "workdir":
			spec.Workdir = &text
		case "timezone":
			spec.Timezone = &text
		case "model":
			spec.Model = &text
		case "provider":
			spec.Provider = &text
		case "effort":
			spec.Effort = &text
		case "interpreter":
			spec.Interpreter = &text
		case "speed":
			spec.Speed = &text
		case "wrap":
			spec.Wrap = &text
		case "mirror":
			spec.Mirror = &text
		case "paused_reason":
			spec.PausedReason = &text
		case "catch_up":
			word := strings.ToLower(text)
			switch word {
			case "yes", "on", "true":
				word = server.CatchUpRun
			case "no", "off", "false":
				word = server.CatchUpSkip
			}
			spec.CatchUp = &word
		case "monitor":
			address, script := server.Monitor(text)
			spec.MonitorURL, spec.MonitorScript = &address, &script
		case "repeat":
			n := 0
			if text != "" {
				parsed, err := strconv.Atoi(text)
				if err != nil || parsed < 0 {
					return errors.New("repeat must be a whole number of runs, or 0 for no limit.")
				}
				n = parsed
			}
			spec.Repeat = &n
		case "grace", "limit":
			length := time.Duration(0)
			if text != "" {
				parsed, err := time.ParseDuration(text)
				if err != nil || parsed < 0 {
					return fmt.Errorf("%s must be a length of time, such as 30m.", key)
				}
				length = parsed
			}
			if key == "grace" {
				spec.Grace = &length
			} else {
				spec.Limit = &length
			}
		case "no_agent", "paused", "attach", "pinned":
			on, err := yes(key, text)
			if err != nil {
				return err
			}
			switch key {
			case "no_agent":
				spec.NoAgent = &on
			case "paused":
				spec.Paused = &on
			case "attach":
				spec.Attach = &on
			case "pinned":
				spec.Pinned = &on
			}
		case "toolsets":
			switch strings.ToLower(text) {
			case "", "default":
				spec.Unrestricted = true
			case "none":
				spec.Toolsets = &[]string{}
			default:
				listed := names(text)
				spec.Toolsets = &listed
			}
		case "writable":
			folders := names(text)
			spec.Writable = &folders
		}
	}
	if err := reading(spec, options, job, jobs); err != nil {
		return err
	}
	if err := triaging(spec, options, job); err != nil {
		return err
	}
	return skills(spec, options, job)
}

// reading applies the reads and continuity options: reads replaces the jobs whose latest answers each run reads, resolved to their IDs
// (empty clears them), and continuity whether each run also reads the job's own previous answer.
func reading(spec *server.Spec, options map[string]*string, job *server.Job, jobs []*server.Job) error {
	reads, continuity := options["reads"], options["continuity"]
	if reads == nil && continuity == nil {
		return nil
	}
	from, keep := []string{}, false
	if job != nil {
		from, keep = job.Reads(), job.Continuity()
	}
	if reads != nil {
		from = []string{}
		for _, ref := range names(*reads) {
			if strings.EqualFold(ref, "self") {
				keep = true
				continue
			}
			found, err := server.Find(jobs, ref)
			if err != nil {
				return err
			}
			if job != nil && found.ID == job.ID {
				keep = true
				continue
			}
			from = append(from, found.ID)
		}
	}
	if continuity != nil {
		on, err := yes("continuity", strings.TrimSpace(*continuity))
		if err != nil {
			return err
		}
		keep = on
	}
	read := server.Reading(from, keep)
	spec.ContextFrom = &read
	return nil
}

// triaging applies the triage, triage_threshold and triage_format options to the job's scoring stage: triage sets its rule (empty removes
// the stage), and the other two change its threshold and output shape, keeping what the job has for the ones not given.
func triaging(spec *server.Spec, options map[string]*string, job *server.Job) error {
	rule, threshold, format := options["triage"], options["triage_threshold"], options["triage_format"]
	if rule == nil && threshold == nil && format == nil {
		return nil
	}
	stage := server.Triage{}
	if job != nil && job.Triage != nil {
		stage = *job.Triage
	}
	if rule != nil {
		stage.Criteria = strings.TrimSpace(*rule)
	}
	if stage.Criteria == "" && rule == nil {
		return errors.New("Set the triage rule first, such as triage=\"only items about outages\", then its threshold or format.")
	}
	if threshold != nil {
		stage.Threshold = 0
		if text := strings.TrimSpace(*threshold); text != "" {
			n, err := strconv.Atoi(text)
			if err != nil || n < 0 || n > 10 {
				return errors.New("triage_threshold must be a whole number from 0 to 10, such as 7.")
			}
			stage.Threshold = n
		}
	}
	if format != nil {
		stage.Format = strings.ToLower(strings.TrimSpace(*format))
	}
	spec.Triage = &stage
	return nil
}

// skills applies the skills, +skill and -skill options: skills replaces the list (empty clears it), and +skill and -skill add or remove
// skills from the job's current list.
func skills(spec *server.Spec, options map[string]*string, job *server.Job) error {
	add, remove := options["+skill"], options["-skill"]
	if options["skills"] == nil && add == nil && remove == nil {
		return nil
	}
	var list []string
	switch {
	case options["skills"] != nil:
		list = names(*options["skills"])
	case job != nil:
		list = slices.Clone(job.Skills)
	}
	if remove != nil {
		gone := names(*remove)
		list = slices.DeleteFunc(list, func(name string) bool { return slices.Contains(gone, name) })
	}
	if add != nil {
		for _, name := range names(*add) {
			if !slices.Contains(list, name) {
				list = append(list, name)
			}
		}
	}
	spec.Skills = &list
	return nil
}

// names splits a comma-separated list, dropping blanks.
func names(text string) []string {
	var out []string
	for _, name := range strings.Split(text, ",") {
		if name = strings.TrimSpace(name); name != "" {
			out = append(out, name)
		}
	}
	return out
}

// yes parses an on/off option value, where an empty value is on.
func yes(key, text string) (bool, error) {
	switch strings.ToLower(text) {
	case "", "yes", "on", "true", "1":
		return true, nil
	case "no", "off", "false", "0":
		return false, nil
	}
	return false, fmt.Errorf("%s must be yes or no.", key)
}
