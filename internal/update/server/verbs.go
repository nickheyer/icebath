package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/update"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs executes the verbs of /update and formats plain-text responses.
type Verbs struct {
	config  *config.Config
	updater *update.Updater
}

// From identifies the caller of a /update command.
type From struct {
	// Profile is the target profile name.
	Profile string
	// By is "slash", "chat", or "client" for a caller of UpdateService.Command.
	By string
	// Limited restricts the caller to the verbs that only read.
	Limited bool
	// Session is the session the command ran in, which leads to the chat it came from, if any.
	Session string
}

// Confined reports whether the request's connection was authenticated by a ticket without local host-wide interactive reach
// (such as a profile-scoped, agent, or web-delegated ticket). Updating, restarting servers, and changing the channel act on the
// whole installation, so such a caller may only read.
func Confined(ctx context.Context) bool {
	_, ticketed := server.Granted(ctx)
	return ticketed && !server.Here(ctx)
}

// usage lists the /update syntax.
const usage = "[check|plan|channel [<name>]|channels|history|show <id>|settle|fleet|restart|id] [--yes] [--force] [--channel <name>] " +
	"[--branch <name>] [--backup|--no-backup] [--no-restart] [--switch-branch] [--keep-stash]"

// guide lists the /update arguments and their effects.
const guide = "**/update**: install the latest build from your update channel.\n" +
	"\n" +
	"  `/update`                 Update now. Asks before downgrading or stopping processes (--yes confirms)\n" +
	"  `check`                   Check for updates\n" +
	"  `plan`                    Preview the update\n" +
	"  `channel [<name>]`        Show or change the channel: stable, main or a custom name\n" +
	"  `channels`                List available channels\n" +
	"  `history`                 Show update history\n" +
	"  `show <id>`               Show update steps and unfinished work\n" +
	"  `settle`                  Complete unfinished update steps\n" +
	"  `fleet`                   List running icebath processes and the builds they run\n" +
	"  `restart`                 Restart service-managed servers still on an older build\n" +
	"  `id`                      Show this installation's ID\n" +
	"\n" +
	"Options: --channel <name> or --branch <name> applies to this update only. Use --backup for a full backup first or --no-backup to skip it. --no-restart leaves servers running. --force stops the processes the update closes or restarts at once instead of waiting for their work to finish. Source checkouts also support --switch-branch and --keep-stash."

// Run parses and executes the words of a /update command. A chat app splits long replies into multiple messages.
func (v *Verbs) Run(ctx context.Context, from From, line string) (string, error) {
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
	reads := map[string]bool{"check": true, "plan": true, "channels": true, "history": true, "show": true, "fleet": true, "id": true}
	if (from.Limited || Confined(ctx)) && !reads[verb] && !(verb == "channel" && len(words) == 0) {
		who := "Only admins can run updates here."
		if !from.Limited {
			who = "This connection cannot modify host installations, and updates change the whole computer."
		}
		return "", errors.New(who + " Allowed commands: /update check, plan, channels, history, show, and fleet.")
	}
	takes := slash.Options{Flags: "yes force backup no-backup no-restart switch-branch keep-stash", Values: "channel branch"}
	if verb != "" {
		takes = slash.Options{}
	}
	given, err := slash.Parse("update", verb, usage, takes, line, words)
	if err != nil {
		return "", err
	}
	// A change to the installation stops or starts servers, held as UpdateService holds it.
	if verb == "" || verb == "settle" || verb == "restart" || verb == "channel" && len(given.Words) > 0 {
		if err := server.Demand(ctx, server.CanLower, strings.TrimSpace("/update "+verb)); err != nil {
			return "", err
		}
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
			return "Current channel: " + st.Channel + chosen(st) + ". Use /update channel <name> to switch.", nil
		}
		name, err := given.One("Specify one channel, such as stable, main, or canary.")
		if err != nil {
			return "", err
		}
		return v.updater.SetChannel(name)
	case "channels":
		return v.channels(ctx)
	case "history":
		return v.history(), nil
	case "show":
		id, err := given.One("Specify one update ID from /update history.")
		if err != nil {
			return "", err
		}
		r, ok := v.updater.Receipt(id)
		if !ok {
			return "", fmt.Errorf("Update %s not found. Run /update history to list updates.", strs.Typed(id))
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
		return said + "\nNo pending post-update tasks remain.", nil
	case "fleet":
		return v.fleet(), nil
	case "restart":
		ask, _ := v.updater.Asked(from.Profile, from.Session)
		said, err := v.updater.RestartAsked(ctx, nil, ask)
		if err != nil {
			return "", err
		}
		return strings.Join(said, "\n"), nil
	case "id":
		return install.ID(), nil
	}
	return "", slash.Wrong("update", usage, strs.Typed(verb)+" is not a verb of /update.")
}

// chosen formats the source of the active channel selection.
func chosen(st update.Standing) string {
	switch st.From {
	case "record":
		return " (configured)"
	case "stamp":
		return " (from installer)"
	}
	return " (default)"
}

// apply executes an update with the parsed options and returns progress lines or a confirmation prompt.
func (v *Verbs) apply(ctx context.Context, from From, given slash.Given) (string, error) {
	opts := update.Options{Channel: given.Value("channel"), Branch: given.Value("branch"), Yes: given.Has("yes"),
		NoRestart: given.Has("no-restart"), SwitchBranch: given.Has("switch-branch"), KeepStash: given.Has("keep-stash"),
		Force: given.Has("force"), By: from.By, Profile: from.Profile, Session: from.Session}
	switch {
	case given.Has("backup") && given.Has("no-backup"):
		return "", given.Wrong("--backup and --no-backup cannot be used together.")
	case given.Has("backup"):
		opts.Backup = "full"
	case given.Has("no-backup"):
		opts.Backup = "off"
	}
	// An update asked from a chat shows its progress there while it runs; the lines not shown yet make up the answer.
	var feed *streamed
	if ask, asked := v.updater.Asked(from.Profile, from.Session); asked && ask.Post != nil {
		feed = streaming(ctx, ask.Post)
	}
	var lines []string
	done, err := v.updater.Apply(ctx, opts, func(p update.Progress) {
		switch {
		case p.Line == "":
		case feed != nil:
			feed.add(p.Line)
		default:
			lines = append(lines, p.Line)
		}
	})
	if feed != nil {
		lines = feed.end()
	}
	if question, asked := errors.AsType[*update.Question](err); asked {
		return question.Text + "\nRun /update --yes" + again(given) + " to proceed.", nil
	}
	if err != nil {
		if done != nil && len(lines) > 0 {
			return "", errors.New(strings.Join(append(lines, err.Error()), "\n"))
		}
		return "", err
	}
	return strings.Join(lines, "\n"), nil
}

// again reconstructs CLI flags for a confirmation prompt.
func again(given slash.Given) string {
	var out string
	for _, name := range []string{"channel", "branch"} {
		if value := given.Value(name); value != "" {
			out += " --" + name + " " + value
		}
	}
	for _, name := range []string{"force", "backup", "no-backup", "no-restart", "switch-branch", "keep-stash"} {
		if given.Has(name) {
			out += " --" + name
		}
	}
	return out
}

// channels formats the available update channels, marking the current one.
func (v *Verbs) channels(ctx context.Context) (string, error) {
	listed, problem := v.updater.Channels(ctx)
	current := v.updater.Standing().Channel
	var lines []string
	for _, c := range listed {
		line := "  " + c.Name
		if c.Name == current {
			line += " (current)"
		}
		if about := cmp.Or(c.About, c.Title); about != "" {
			line += " - " + about
		}
		if c.Into != "" {
			line += ", redirects to " + c.Into
		}
		lines = append(lines, line)
	}
	if problem != "" {
		lines = append(lines, "", problem)
	}
	return "Channels:\n" + strings.Join(lines, "\n"), nil
}

// fleet lists every running icebath process with the build it runs, marking the ones still on an older build than the installed one.
func (v *Verbs) fleet() string {
	members, disk, known := v.updater.Fleet()
	if len(members) == 0 {
		return "No running icebath processes are registered."
	}
	lines := []string{"Running icebath processes:"}
	if known {
		lines[0] = "Running icebath processes (installed build " + disk.Shown() + "):"
	}
	stale := 0
	for _, m := range members {
		line := fmt.Sprintf("  %s %d", m.Purpose, m.PID)
		if m.Profile != "" {
			line += " on " + m.Profile
		}
		line += "  " + m.Build.Shown()
		switch m.State {
		case update.Behind:
			line += "  older build"
			stale++
		case update.External:
			line += "  another installation at " + m.Program
		}
		if m.Supervisor.Kind != "" {
			line += "  under " + m.Supervisor.Said()
		}
		if m.Self {
			line += "  (this process)"
		}
		lines = append(lines, line)
	}
	if stale > 0 {
		lines = append(lines, "Run /update restart to restart service-managed servers on the installed build.")
	}
	return strings.Join(lines, "\n")
}

// history returns this install's updates, newest first, one per line.
func (v *Verbs) history() string {
	receipts := v.updater.History()
	if len(receipts) == 0 {
		return "No update history recorded yet."
	}
	var lines []string
	for _, r := range receipts {
		line := fmt.Sprintf("  %s  %s  %s", r.ID, r.Started.Local().Format("2006-01-02 15:04"), r.Outcome)
		switch {
		case r.To != nil:
			line += "  " + r.From.Shown() + " → " + r.To.Shown()
		case r.Reason != "":
			line += "  " + strs.Line(r.Reason)
		}
		lines = append(lines, line)
	}
	return "Update history (newest first):\n" + strings.Join(lines, "\n") + "\nRun /update show <id> for details."
}

// Shown formats a full update receipt for display.
func Shown(r update.Receipt) string {
	lines := []string{fmt.Sprintf("Update %s, %s, started %s by %s.", r.ID, r.Outcome, r.Started.Local().Format(time.DateTime), r.By)}
	if r.To != nil {
		lines = append(lines, "From "+r.From.Shown()+" to "+r.To.Shown()+" on "+r.Channel+".")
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
		lines = append(lines, fmt.Sprintf("  %s %d (%s): %s", p.Purpose, p.PID, cmp.Or(p.Supervisor, "started manually"),
			cmp.Or(p.Outcome, p.Answer, p.Want)))
	}
	for _, f := range r.Followups {
		lines = append(lines, "  Pending: "+f.Reason+" "+f.Retry)
	}
	for _, a := range r.Actions {
		lines = append(lines, "  To do: "+a.Reason)
	}
	if !r.Completed.IsZero() {
		lines = append(lines, "Post-update tasks completed at "+r.Completed.Local().Format(time.DateTime)+".")
	}
	return strings.Join(lines, "\n")
}
