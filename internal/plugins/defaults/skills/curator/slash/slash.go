package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/skills/curator/server"
	coreserver "github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// usage lists the /curator verbs.
const usage = "[status|skills|run|preview|stop|pause|resume|runs|undo <run>|changes [skill]|revert <change>|" +
	"<pin|unpin|lock|unlock|adopt|archive|restore> <skill>|prune <days>|purge <days>|snapshots|compare <snapshot>|drop <snapshot>|" +
	"backup [reason]|rollback [snapshot] [folder]]"

// guide is the /curator help text.
const guide = "/curator maintains agent-written skills: it marks idle skills as stale, archives unused skills and optionally merges overlapping skills. With no verb, it shows status.\n" +
	"skills lists the profile's skills with their state, use and what the curator may do with them. Use run to start cleanup or preview to see planned changes. stop, pause and resume control the curator. runs shows run history, undo <run> reverses a run, changes [skill] shows edits, and revert <change> reverses one edit.\n" +
	"pin, unpin, lock, unlock, adopt, archive and restore each act on one skill. prune <days> archives skills unused for that many days. purge <days> deletes skills archived that long ago.\n" +
	"snapshots lists backups taken before runs. compare <snapshot> shows what changed since a snapshot, and drop <snapshot> deletes a snapshot. backup [reason] creates a backup. rollback [snapshot] [folder] restores all skills or a selected skill folder, using the latest snapshot by default."

// shown limits the number of runs and changes displayed per list.
const shown = 10

type commands struct {
	curator *server.Curator
}

func Register(registry *slash.Registry, curator *server.Curator) {
	registry.Register(commands{curator: curator})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "curator", UiAction: slash.OpenView("curator"), Usage: usage, Help: "Maintain agent-created skills", Run: c.curate}}
}

// curate handles the /curator slash command.
func (c commands) curate(ctx context.Context, call *slash.Call) (string, error) {
	return slash.Answered(c.answer(ctx, call))
}

func (c commands) answer(ctx context.Context, call *slash.Call) (string, error) {
	words, err := strs.Chat(call.Argument)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) || slash.Asked(words, 0) {
		return guide, nil
	}
	if call.Config == nil {
		return "", errors.New("/curator requires an active session.")
	}
	cfg := call.Config
	verb := ""
	if len(words) > 0 {
		verb, words = strings.ToLower(words[0].Text), words[1:]
	}
	given, err := slash.Parse("curator", verb, usage, slash.Options{}, call.Argument, words)
	if err != nil {
		return "", err
	}
	switch verb {
	case "", "status":
		return c.status(cfg)
	case "skills":
		if len(given.Words) > 0 {
			return "", given.Wrong("/curator skills takes nothing after it.")
		}
		return c.tended(ctx, cfg)
	case "compare":
		id, err := given.One("Specify the snapshot ID from /curator snapshots.")
		if err != nil {
			return "", err
		}
		return c.compare(cfg, id)
	case "drop":
		id, err := given.One("Specify the snapshot ID from /curator snapshots.")
		if err != nil {
			return "", err
		}
		if err := locks(ctx, verb); err != nil {
			return "", err
		}
		return c.curator.Drop(cfg, id)
	case "run":
		if err := locks(ctx, verb); err != nil {
			return "", err
		}
		if err := c.curator.Begin(cfg, false, nil, nil); err != nil {
			return "", err
		}
		return "The curator is cleaning up your skills now. It will report changes when finished, and /curator runs lists them.", nil
	case "preview":
		return c.preview(ctx, cfg)
	case "stop":
		return c.curator.Halt(cfg)
	case "pause", "resume":
		if err := c.curator.Pause(cfg, verb == "pause"); err != nil {
			return "", err
		}
		if verb == "pause" {
			return "The curator is paused until resumed.", nil
		}
		return "Automatic curator runs are enabled again.", nil
	case "runs":
		return c.runs(cfg), nil
	case "undo":
		id, err := given.One("Specify the run ID from /curator runs.")
		if err != nil {
			return "", err
		}
		if err := locks(ctx, verb); err != nil {
			return "", err
		}
		return c.curator.Undo(ctx, cfg, id)
	case "changes":
		return c.changes(cfg, given.Rest(0))
	case "revert":
		id, err := given.One("Specify the change ID from /curator changes.")
		if err != nil {
			return "", err
		}
		if err := locks(ctx, verb); err != nil {
			return "", err
		}
		said, err := c.curator.Revert(ctx, cfg, id)
		if err != nil {
			return "", fmt.Errorf("Failed to revert change. %s", strs.Full(err.Error()))
		}
		return said, nil
	case "pin", "unpin", "lock", "unlock", "adopt", "archive", "restore":
		name, err := given.One("Specify the skill name.")
		if err != nil {
			return "", err
		}
		return c.act(ctx, cfg, verb, name)
	case "prune", "purge":
		typed, err := given.One("Specify the number of days, such as 30.")
		if err != nil {
			return "", err
		}
		days, err := strconv.Atoi(typed)
		if err != nil || days < 1 {
			return "", given.Wrong("Specify the number of days, such as 30.")
		}
		if err := locks(ctx, verb); err != nil {
			return "", err
		}
		clean := c.curator.Prune
		if verb == "purge" {
			clean = c.curator.Purge
		}
		_, said, err := clean(ctx, cfg, days, false)
		return said, err
	case "snapshots":
		return c.snapshots(cfg)
	case "backup":
		return c.curator.Backup(cfg, given.Rest(0))
	case "rollback":
		if err := locks(ctx, verb); err != nil {
			return "", err
		}
		return c.rollback(ctx, cfg, given)
	}
	return "", slash.Wrong("curator", usage, fmt.Sprintf("/curator has no verb %s. ", strs.Typed(verb))+guide)
}

// tended lists the profile's skills with their state, use and what the curator may do with each, archived skills last.
func (c commands) tended(ctx context.Context, cfg *config.Config) (string, error) {
	found, err := c.curator.Skills(ctx, cfg)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "This profile has no skills yet.", nil
	}
	lines := []string{"**Skills, with what the curator may do with them:**"}
	for _, skill := range found {
		var marks []string
		for _, mark := range []struct {
			on   bool
			word string
		}{{skill.Tended, "managed by the curator"}, {skill.Pinned, "pinned"}, {skill.Locked, "locked"},
			{skill.Needed, "loaded by name by a job, bundle or setting"}} {
			if mark.on {
				marks = append(marks, mark.word)
			}
		}
		line := fmt.Sprintf("- `%s` %s, from %s, used %s", skill.Name, cmp.Or(skill.State, skills.StateActive), cmp.Or(skill.Provenance,
			"an unknown source"), strs.Count(int(skill.Uses), "time"))
		if !skill.LastActive.IsZero() {
			line += ", last " + strs.Relative(skill.LastActive)
		}
		if len(marks) > 0 {
			line += ". " + strs.Capital(strs.And(marks))
		}
		lines = append(lines, line+".")
	}
	return strings.Join(append(lines, "", "/curator pin, lock, adopt or archive <skill> changes what the curator does with a skill."),
		"\n"), nil
}

// compare words what changed since a snapshot, against the next newer snapshot or the current skills.
func (c commands) compare(cfg *config.Config, id string) (string, error) {
	diff, err := c.curator.Compare(cfg, id)
	if err != nil {
		return "", err
	}
	against := "the current skills"
	if other := diff.GetAgainst(); other != "" {
		against = "snapshot " + other
	}
	if len(diff.GetChanges()) == 0 {
		return "Nothing changed between snapshot " + id + " and " + against + ".", nil
	}
	lines := []string{fmt.Sprintf("**%s changed between snapshot %s and %s**", strs.Count(len(diff.GetChanges()), "file"), id, against)}
	if folders := diff.GetSkills(); len(folders) > 0 {
		lines = append(lines, "Skills: "+strings.Join(folders, ", ")+".")
	}
	for _, change := range diff.GetChanges() {
		line := fmt.Sprintf("- `%s` %s", change.GetPath(), change.GetKind())
		if text := strings.TrimRight(change.GetDiff(), "\n"); text != "" {
			line += "\n```diff\n" + text + "\n```"
		}
		lines = append(lines, line)
	}
	return strings.Join(append(lines, "", "/curator rollback "+id+" [folder] restores the skills, or one skill folder, to this snapshot."),
		"\n"), nil
}

// status returns the current curator status, last run time, and latest summary.
func (c commands) status(cfg *config.Config) (string, error) {
	paused, running, last, runs, history := c.curator.State(cfg)
	state := "Automatic runs occur while you are idle."
	switch {
	case running:
		state = "Currently running."
	case paused:
		state = "Paused. Runs only when started manually."
	}
	lines := []string{"**Skill curator.** " + state}
	if !last.IsZero() {
		lines = append(lines, "Last ran "+strs.Relative(last)+", "+strs.Count(runs, "run")+" total.")
	} else {
		lines = append(lines, "Never run yet.")
	}
	if len(history) > 0 {
		lines = append(lines, "Latest run: "+strs.Sentence(history[0].Summary()))
	}
	if snaps, err := c.curator.Snapshots(cfg); err == nil && len(snaps) > 0 {
		lines = append(lines, strs.Count(len(snaps), "snapshot")+" retained, newest "+strs.Relative(snaps[0].Created)+".")
	}
	return strings.Join(append(lines, "", "/curator help shows available commands."), "\n"), nil
}

// preview runs a curator preview and returns a formatted summary of planned changes.
func (c commands) preview(ctx context.Context, cfg *config.Config) (string, error) {
	type outcome struct {
		run server.Run
		err error
	}
	ended := make(chan outcome, 1)
	// Skip unhandled-completion notifications since previews make no changes.
	heard := func(run server.Run, err error) bool {
		ended <- outcome{run, err}
		return true
	}
	if err := c.curator.Begin(cfg, true, nil, heard); err != nil {
		return "", err
	}
	var done outcome
	select {
	case done = <-ended:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	run := done.run
	lines := []string{"**Preview.** " + run.Summary()}
	var merges []string
	for _, merge := range run.Merges {
		merges = append(merges, merge.From+" into "+merge.Into)
	}
	// Format each category in a Markdown list so chat renders one entry per line.
	var parts []string
	for _, part := range []struct {
		title string
		names []string
	}{{"To mark stale", run.Stale}, {"Back in use", run.Revived}, {"To archive", run.Archived}, {"To delete from the archive", run.Deleted},
		{"To merge", merges}, {"To create", run.Created}, {"To change", run.Changed}} {
		if len(part.names) > 0 {
			parts = append(parts, "- "+part.title+": "+strs.And(part.names)+".")
		}
	}
	if len(parts) > 0 {
		lines = append(append(lines, ""), parts...)
	}
	if words := strings.TrimSpace(run.Words); words != "" {
		lines = append(lines, "", "**Planned merge pass changes**", "", words)
	}
	return strings.Join(lines, "\n"), nil
}

// runs lists recent curator runs, newest first.
func (c commands) runs(cfg *config.Config) string {
	_, _, _, _, history := c.curator.State(cfg)
	if len(history) == 0 {
		return "No curator runs recorded yet."
	}
	lines := []string{"**Curator runs, newest first:**"}
	for _, run := range history[:min(len(history), shown)] {
		kind := "Run"
		switch {
		case run.Preview:
			kind = "Preview"
		case run.Undone:
			kind = "Restore"
		}
		lines = append(lines, fmt.Sprintf("- `%s` %s, %s: %s", run.ID, kind, strs.Relative(run.Started), run.Summary()))
	}
	return strings.Join(append(lines, "", "/curator undo <run> reverts all changes made by a run."), "\n")
}

// changes lists recent skill edits, optionally filtered by skill.
func (c commands) changes(cfg *config.Config, skill string) (string, error) {
	entries, err := c.curator.Changes(cfg, skill, shown)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 {
		return "No changes to skills yet.", nil
	}
	lines := []string{"**Changes to skills, newest first:**"}
	for _, entry := range entries {
		when := entry.TS
		if at, err := time.Parse(time.RFC3339Nano, entry.TS); err == nil {
			when = strs.Relative(at)
		}
		who := strs.Capital(entry.Actor)
		if entry.Actor == skills.ActorUser {
			who = "You"
		}
		wording, _ := skills.Worded(entry.Action)
		lines = append(lines, fmt.Sprintf("- `%s` %s: %s %s %s.", entry.ID, when, who, cmp.Or(wording.Did, entry.Action), entry.Skill))
	}
	return strings.Join(append(lines, "", "/curator revert <change> reverts a single change."), "\n"), nil
}

// act dispatches single-skill actions to the curator.
func (c commands) act(ctx context.Context, cfg *config.Config, verb, name string) (string, error) {
	if verb == "pin" || verb == "unpin" {
		return c.curator.Pin(ctx, cfg, name, verb == "pin")
	}
	// Unlocking a skill removes agent write protection profile-wide, so guarded senders are rejected (tools.GuardOf). Locking is always allowed.
	if why := tools.GuardOf(ctx); verb == "unlock" && why != "" {
		return "", errors.New(why)
	}
	if err := locks(ctx, verb); err != nil {
		return "", err
	}
	switch verb {
	case "lock", "unlock":
		return c.curator.Lock(ctx, cfg, name, verb == "lock")
	case "adopt":
		return c.curator.Adopt(ctx, cfg, name)
	case "archive":
		return c.curator.Archive(ctx, cfg, name)
	}
	return c.curator.Restore(ctx, cfg, name)
}

// locks holds a client running a /curator verb that changes a skill lock or can change a locked skill to CanLock (server.Demand),
// as CuratorService holds the procedure doing the same, so a client nothing proves is the user waits for /confirm here too. Chat senders,
// clients connected with the server's password and the windows and terminals icebath proves are the user's pass.
func locks(ctx context.Context, verb string) error {
	return coreserver.Demand(ctx, coreserver.CanLock, "/curator "+verb)
}

// snapshots lists retained skill snapshots, newest first.
func (c commands) snapshots(cfg *config.Config) (string, error) {
	snaps, err := c.curator.Snapshots(cfg)
	if err != nil {
		return "", err
	}
	if len(snaps) == 0 {
		return "No skill snapshots yet.", nil
	}
	lines := []string{"**Skill snapshots, newest first:**"}
	for _, snap := range snaps {
		lines = append(lines, fmt.Sprintf("- `%s` %s: %s, %s in %s.", snap.ID, strs.Relative(snap.Created), cmp.Or(snap.Reason, "Manual snapshot"),
			strs.Count(snap.SkillFiles, "skill"), strs.Bytes(snap.Bytes)))
	}
	return strings.Join(append(lines, "", "/curator rollback <snapshot> [folder] restores all skills or a specific skill folder."),
		"\n"), nil
}

// rollback restores skills from the given or latest snapshot, optionally scoped to one folder.
func (c commands) rollback(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) > 2 {
		return "", given.Wrong("Specify a snapshot ID and an optional skill folder.")
	}
	id, folder := "", ""
	if len(given.Words) > 0 {
		id = given.Words[0]
	}
	if len(given.Words) > 1 {
		folder = given.Words[1]
	}
	if id == "" {
		snaps, err := c.curator.Snapshots(cfg)
		if err != nil {
			return "", err
		}
		if len(snaps) == 0 {
			return "", errors.New("No skill snapshot is available to restore. Create a snapshot with /curator backup.")
		}
		id = snaps[0].ID
	}
	return c.curator.Rollback(ctx, cfg, id, folder)
}
