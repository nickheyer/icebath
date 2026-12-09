package slash

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/skills/curator/server"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// usage lists the /curator arguments in a chat app
const usage = "[status|run|preview|stop|pause|resume|runs|undo <run>|changes [skill]|revert <change>|" +
	"<pin|unpin|lock|unlock|adopt|archive|restore> <skill>|prune <days>|purge <days>|snapshots|backup [reason]|rollback [snapshot] [folder]]"

// guide is the /curator help text for a chat app
const guide = "/curator maintains agent-written skills: it marks idle skills as stale, archives unused skills and optionally merges overlapping skills. With no arguments, it shows status.\n" +
	"Use run to start cleanup or preview to see planned changes. stop, pause and resume control the curator. runs shows run history, undo <run> reverses a run, changes [skill] shows edits, and revert <change> reverses one edit.\n" +
	"pin, unpin, lock, unlock, adopt, archive and restore each act on one skill. prune <days> archives skills unused for that many days; purge <days> deletes skills archived that long ago.\n" +
	"snapshots lists backups taken before runs. backup [reason] creates a backup. rollback [snapshot] [folder] restores all skills or a selected skill folder, using the latest snapshot by default."

// shown is the number of runs and changes that each list in the command shows, newest first
const shown = 10

type commands struct {
	curator *server.Curator
}

func Register(registry *slash.Registry, curator *server.Curator) {
	registry.Register(commands{curator: curator})
}

func (c commands) Commands(*config.Config) []slash.Command {
	return []slash.Command{{Name: "curator", Usage: usage, Help: "Tidy up the skills the agent wrote", Run: c.curate}}
}

// curate answers /curator in a chat app: the curator state, its runs, the skill changes and the snapshots, and the commands that change them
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
		return "", errors.New("/curator needs a session, and there isn't one here.")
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
	case "run":
		if err := c.curator.Begin(cfg, false, nil, nil); err != nil {
			return "", err
		}
		return "The curator tidies your skills now. Once it ends, it tells you what it changed, and /curator runs shows it.", nil
	case "preview":
		return c.preview(ctx, cfg)
	case "stop":
		return c.curator.Halt(cfg)
	case "pause", "resume":
		if err := c.curator.Pause(cfg, verb == "pause"); err != nil {
			return "", err
		}
		if verb == "pause" {
			return "The curator waits until you resume it.", nil
		}
		return "The curator runs on its own again.", nil
	case "runs":
		return c.runs(cfg), nil
	case "undo":
		id, err := given.One("Give the run's id, which /curator runs lists.")
		if err != nil {
			return "", err
		}
		return c.curator.Undo(ctx, cfg, id)
	case "changes":
		return c.changes(cfg, given.Rest(0))
	case "revert":
		id, err := given.One("Give the change's id, which /curator changes lists.")
		if err != nil {
			return "", err
		}
		if err := c.curator.Revert(ctx, cfg, id); err != nil {
			return "", fmt.Errorf("The change could not be taken back. %s", strs.Full(err.Error()))
		}
		return "The change was reverted. The revert is recorded as a new change, so you can revert it too.", nil
	case "pin", "unpin", "lock", "unlock", "adopt", "archive", "restore":
		name, err := given.One("Give the skill's name.")
		if err != nil {
			return "", err
		}
		return c.act(ctx, cfg, verb, name)
	case "prune", "purge":
		typed, err := given.One("Say how many days, such as 30.")
		if err != nil {
			return "", err
		}
		days, err := strconv.Atoi(typed)
		if err != nil || days < 1 {
			return "", given.Wrong("Say how many days, such as 30.")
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
		return c.rollback(ctx, cfg, given)
	}
	return "", slash.Wrong("curator", usage, fmt.Sprintf("/curator has no %s. ", strs.Typed(verb))+guide)
}

// status returns the curator state: on, paused or running, when it last ran, and what its last run did
func (c commands) status(cfg *config.Config) (string, error) {
	paused, running, last, runs, history := c.curator.State(cfg)
	state := "It runs on its own while you are away."
	switch {
	case running:
		state = "It is running now."
	case paused:
		state = "It is paused, and runs only when you start it."
	}
	lines := []string{"**Skill curator.** " + state}
	if !last.IsZero() {
		lines = append(lines, "Last ran "+strs.Relative(last)+", "+strs.Count(runs, "run")+" in all.")
	} else {
		lines = append(lines, "It never ran yet.")
	}
	if len(history) > 0 {
		lines = append(lines, "The latest: "+strs.Sentence(history[0].Summary()))
	}
	if snaps, err := c.curator.Snapshots(cfg); err == nil && len(snaps) > 0 {
		lines = append(lines, strs.Count(len(snaps), "snapshot")+" of the skills kept, the newest "+strs.Relative(snaps[0].Created)+".")
	}
	return strings.Join(append(lines, "", "/curator help says what it takes."), "\n"), nil
}

// Runs a preview of the curator and waits for it: what a run would do, skill by skill, and what the merge pass would merge
func (c commands) preview(ctx context.Context, cfg *config.Config) (string, error) {
	type outcome struct {
		run server.Run
		err error
	}
	ended := make(chan outcome, 1)
	// A preview changes nothing, so its end is told to nobody else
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
	// Each part is a Markdown list item, so the chat shows one per line instead of folding them into one paragraph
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
		lines = append(lines, "", "**What the merge pass would do**", "", words)
	}
	return strings.Join(lines, "\n"), nil
}

// runs lists the curator runs, newest first, each with its id and what it did
func (c commands) runs(cfg *config.Config) string {
	_, _, _, _, history := c.curator.State(cfg)
	if len(history) == 0 {
		return "The curator has no runs yet."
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
	return strings.Join(append(lines, "", "/curator undo <run> reverts every change a run made."), "\n")
}

// The newest changes to the skills, or to one skill, each with its id, who made it and what it did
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
	return strings.Join(append(lines, "", "/curator revert <change> takes one back."), "\n"), nil
}

// Acts on one skill by the word that names the act
func (c commands) act(ctx context.Context, cfg *config.Config, verb, name string) (string, error) {
	switch verb {
	case "pin", "unpin":
		return c.curator.Pin(ctx, cfg, name, verb == "pin")
	case "lock", "unlock":
		return c.curator.Lock(ctx, cfg, name, verb == "lock")
	case "adopt":
		return c.curator.Adopt(ctx, cfg, name)
	case "archive":
		return c.curator.Archive(ctx, cfg, name)
	}
	return c.curator.Restore(ctx, cfg, name)
}

// snapshots lists the skill snapshots, newest first, each with its id, its reason, its skill count and its size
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
		lines = append(lines, fmt.Sprintf("- `%s` %s: %s, %s in %s.", snap.ID, strs.Relative(snap.Created), cmp.Or(snap.Reason, "Taken by hand"),
			strs.Count(snap.SkillFiles, "skill"), strs.Bytes(snap.Bytes)))
	}
	return strings.Join(append(lines, "", "/curator rollback <snapshot> [folder] restores every skill, or only the skill in that folder."),
		"\n"), nil
}

// rollback restores the skills from the given snapshot, or from the newest snapshot when none is given. With a folder, it restores only the
// skill in that folder
func (c commands) rollback(ctx context.Context, cfg *config.Config, given slash.Given) (string, error) {
	if len(given.Words) > 2 {
		return "", given.Wrong("Give the snapshot, and a skill's folder to restore only that skill.")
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
			return "", errors.New("There is no skill snapshot to restore. Create a snapshot with /curator backup.")
		}
		id = snaps[0].ID
	}
	return c.curator.Rollback(ctx, cfg, id, folder)
}
