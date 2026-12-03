package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/internal/update"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words of /update as the chat apps, the sessions and the Update page run them, answered in text a person reads
type Verbs struct {
	config  *config.Config
	updater *update.Updater
}

// Who runs words of /update
type From struct {
	// Profile of the session or window they were typed in
	Profile string
	// slash for a session, chat for a chat app, screen for the Update page
	By string
	// A person a chat app limits to some of its commands, who runs only the words that read
	Limited bool
	// Typed in a session or a chat app, where a long answer is cut to what one message of a chat app takes
	Chat bool
}

// What /update takes
const usage = "[check|plan|channel [<name>]|channels|history|show <id>|settle|id] [--yes] [--channel <name>] [--branch <name>] " +
	"[--backup|--no-backup] [--no-restart] [--switch-branch] [--keep-stash]"

// The words of /update a person uses, each with what it does
const guide = "**/update** — update icebath to the newest build of its channel.\n" +
	"\n" +
	"  `/update`                 Update now; asks first when it would move back or close windows (`--yes` goes ahead)\n" +
	"  `check`                   Look for a newer version now\n" +
	"  `plan`                    What an update would do, changing nothing\n" +
	"  `channel [<name>]`        The channel this install follows, or follow another: stable, main or a named one\n" +
	"  `channels`                The channels to pick from\n" +
	"  `history`                 The updates of this install\n" +
	"  `show <id>`               One update whole: its steps and what it owes\n" +
	"  `settle`                  Finish what an update left part way or still owes\n" +
	"  `id`                      The id of this install\n" +
	"\n" +
	"Options of an update: `--channel <name>` or `--branch <name>` for this update alone, `--backup` (a full backup first) or " +
	"`--no-backup`, `--no-restart` (leave servers a service manager runs), and for a source checkout `--switch-branch` and `--keep-stash`."

// Longest answer one message of a chat app takes
const chatLimit = 3500

// Runs the line; what it answered, or an error the person reads
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
	said, err := v.answered(ctx, from, line)
	if !from.Chat || err != nil {
		return said, err
	}
	return strs.Clip(cmp.Or(strings.TrimSpace(said), "(no output)"), chatLimit), nil
}

func (v *Verbs) answered(ctx context.Context, from From, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	verb := ""
	if len(words) > 0 && !strings.HasPrefix(words[0].Text, "-") {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	reads := map[string]bool{"check": true, "plan": true, "channels": true, "history": true, "show": true, "id": true}
	if from.Limited && !reads[verb] && !(verb == "channel" && len(words) == 0) {
		return "", errors.New("Only the command admins may update icebath here. You may run /update check, plan, channels, history and show.")
	}
	takes := slash.Options{Flags: "yes backup no-backup no-restart switch-branch keep-stash", Values: "channel branch"}
	if verb != "" {
		takes = slash.Options{}
	}
	given, err := slash.Parse("update", verb, usage, takes, line, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "":
		return v.apply(ctx, from, given)
	case "check":
		found, err := v.updater.Check(ctx)
		if err != nil {
			return "", err
		}
		return found.Said(), nil
	case "plan":
		p, err := v.updater.Plan(ctx, update.Options{By: from.By, Profile: from.Profile})
		if err != nil {
			return "", err
		}
		return strings.Join(p.Said(), "\n"), nil
	case "channel":
		if len(given.Words) == 0 {
			st := v.updater.Standing()
			return "This icebath follows the " + st.Channel + " channel" + chosen(st) + ". /update channel <name> follows another.", nil
		}
		name, err := given.One("Name one channel, such as stable, main or canary.")
		if err != nil {
			return "", err
		}
		return v.updater.SetChannel(name)
	case "channels":
		return v.channels(ctx)
	case "history":
		return v.history(), nil
	case "show":
		id, err := given.One("Name one update by its id, as /update history lists them.")
		if err != nil {
			return "", err
		}
		r, ok := v.updater.Receipt(id)
		if !ok {
			return "", fmt.Errorf("No update of this icebath has the id %s. /update history lists them.", strs.Typed(id))
		}
		return Shown(r), nil
	case "settle":
		said, err := v.updater.Recover()
		if err != nil {
			return "", err
		}
		if _, err := v.updater.Settle(ctx); err != nil {
			return said + "\n" + err.Error(), nil
		}
		return said + "\nNothing an update owes is left.", nil
	case "id":
		return install.ID(), nil
	}
	return "", slash.Wrong("update", usage, fmt.Sprintf("/update checks, plans, sets the channel, lists channels or updates, shows one, "+
		"settles or gives the id, and %s is none of those.", strs.Typed(verb)))
}

// Why the install follows its channel, in words after its name
func chosen(st update.Standing) string {
	switch st.From {
	case "record":
		return ", which was chosen for it"
	case "stamp":
		return ", which its installer was given"
	}
	return ", the default"
}

// Updates icebath as the options say, the steps said one a line; a question answered as what to send to go ahead
func (v *Verbs) apply(ctx context.Context, from From, given slash.Given) (string, error) {
	opts := update.Options{Channel: given.Value("channel"), Branch: given.Value("branch"), Yes: given.Has("yes"),
		NoRestart: given.Has("no-restart"), SwitchBranch: given.Has("switch-branch"), KeepStash: given.Has("keep-stash"), By: from.By,
		Profile: from.Profile}
	switch {
	case given.Has("backup") && given.Has("no-backup"):
		return "", given.Wrong("--backup and --no-backup ask for opposite things. Give one of them.")
	case given.Has("backup"):
		opts.Backup = "full"
	case given.Has("no-backup"):
		opts.Backup = "off"
	}
	var lines []string
	done, err := v.updater.Apply(ctx, opts, func(p update.Progress) {
		if p.Line != "" {
			lines = append(lines, p.Line)
		}
	})
	if question, asked := errors.AsType[*update.Question](err); asked {
		return question.Text + "\nSend /update --yes" + again(given) + " to go ahead.", nil
	}
	if err != nil {
		if done != nil && len(lines) > 0 {
			return "", errors.New(strings.Join(append(lines, err.Error()), "\n"))
		}
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

// The options given again for an answer that says what to send
func again(given slash.Given) string {
	var out string
	for _, name := range []string{"channel", "branch"} {
		if value := given.Value(name); value != "" {
			out += " --" + name + " " + value
		}
	}
	for _, name := range []string{"backup", "no-backup", "no-restart", "switch-branch", "keep-stash"} {
		if given.Has(name) {
			out += " --" + name
		}
	}
	return out
}

// The channels to pick from, the one followed marked
func (v *Verbs) channels(ctx context.Context) (string, error) {
	listed, problem := v.updater.Channels(ctx)
	current := v.updater.Standing().Channel
	var lines []string
	for _, c := range listed {
		line := "  " + c.Name
		if c.Name == current {
			line += " (followed)"
		}
		if about := cmp.Or(c.About, c.Title); about != "" {
			line += " — " + about
		}
		if c.Into != "" {
			line += ", retired into " + c.Into
		}
		lines = append(lines, line)
	}
	if problem != "" {
		lines = append(lines, "", problem)
	}
	return "Channels:\n" + strings.Join(lines, "\n"), nil
}

// The updates of this install, newest first, one a line
func (v *Verbs) history() string {
	receipts := v.updater.History()
	if len(receipts) == 0 {
		return "This icebath kept no update yet."
	}
	var lines []string
	for _, r := range receipts {
		line := fmt.Sprintf("  %s  %s  %s", r.ID, r.Started.Local().Format("2006-01-02 15:04"), r.Outcome)
		switch {
		case r.To != nil:
			line += "  " + r.From.Shown() + " → " + r.To.Shown()
		case r.Reason != "":
			line += "  " + strs.Clip(strs.Line(r.Reason), 80)
		}
		lines = append(lines, line)
	}
	return "Updates of this icebath, newest first:\n" + strings.Join(lines, "\n") + "\n/update show <id> shows one whole."
}

// One update whole as a person reads it: what it was, its steps, the other processes, what it owes and what the person has to do
func Shown(r update.Receipt) string {
	lines := []string{fmt.Sprintf("Update %s, %s, started %s by %s.", r.ID, r.Outcome, r.Started.Local().Format(time.DateTime), r.By)}
	if r.To != nil {
		lines = append(lines, "From "+r.From.Shown()+" to "+r.To.Shown()+" of "+r.Channel+".")
	}
	if r.Reason != "" {
		lines = append(lines, r.Reason)
	}
	if r.Checked != "" {
		lines = append(lines, r.Checked)
	}
	for _, step := range r.Steps {
		mark := "✓"
		if !step.OK {
			mark = "✗"
		}
		lines = append(lines, "  "+mark+" "+step.Detail)
	}
	for _, p := range r.Processes {
		lines = append(lines, fmt.Sprintf("  %s %d (%s): %s", p.Purpose, p.PID, cmp.Or(p.Supervisor, "started by hand"),
			cmp.Or(p.Outcome, p.Answer, p.Want)))
	}
	for _, f := range r.Followups {
		lines = append(lines, "  Owed: "+f.Reason+" "+f.Retry)
	}
	for _, a := range r.Actions {
		lines = append(lines, "  To do: "+a.Reason)
	}
	if !r.Completed.IsZero() {
		lines = append(lines, "The new program settled what the update owed at "+r.Completed.Local().Format(time.DateTime)+".")
	}
	return strings.Join(lines, "\n")
}
