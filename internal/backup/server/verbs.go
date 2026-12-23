package server

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/backup"
	backupconfig "github.com/lotekrelay/icebath/v2/internal/backup/config"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Verbs runs the verbs of /backup and /snapshot.
type Verbs struct {
	config *config.Config
	backup *backup.Backup
}

// From describes the caller's execution context for /backup and /snapshot.
type From struct {
	// Limited restricts the caller to the verbs that only read.
	Limited bool
	// Here indicates one of icebath's own clients, not a chat app, where the verbs that change icebath's data and writing an archive
	// to a chosen path are allowed.
	Here bool
	// Scoped indicates a connection held to one profile (server.Scoped), which can use no verb (Scoped).
	Scoped bool
}

// Slash command names handled by Verbs.
const (
	Command         = "backup"
	SnapshotCommand = "snapshot"
)

// verb defines a single verb of /backup or /snapshot and its permission requirements.
type verb struct {
	name    string
	aliases []string
	usage   string
	about   string
	// Option definitions: boolean options, single-value options, and repeatable list options.
	flags, values, lists string
	// Verbs that only read are allowed even for Limited callers.
	reads bool
	// Verbs that change icebath's data require one of icebath's own clients (Here).
	here bool
	run  func(c *call) (string, error)
}

// call stores the parsed arguments and context for one verb.
type call struct {
	ctx  context.Context
	from From
	// command is the slash command that was run, Command or SnapshotCommand.
	command string
	verb    verb
	slash.Given
}

// verbs returns the verbs of command.
func (v *Verbs) verbs(command string) []verb {
	if command == SnapshotCommand {
		return []verb{
			{name: "list", aliases: []string{"ls"}, usage: "list", about: "List stored snapshots, newest first", reads: true, run: v.snapshots},
			{name: "create", aliases: []string{"take", "new"}, usage: "create [label]", about: "Create a snapshot of all profiles",
				run: v.snapshot},
			{name: "restore", usage: "restore <id|number> [--profile name]... [--as name] [--alone|--common] [--trust]",
				about: "Restore a snapshot", flags: "alone common trust", values: "as", lists: "profile", here: true, run: v.restoreSnapshot},
			{name: "prune", usage: "prune [N]", about: "Delete older snapshots, keeping the newest N", here: true,
				run: v.pruneSnapshots},
			{name: "remove", aliases: []string{"rm", "delete"}, usage: "remove <id|number>", about: "Delete a snapshot", here: true,
				run: v.removeSnapshot},
		}
	}
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list", about: "List stored archives (newest first) and backup schedule", reads: true,
			run: v.archives},
		{name: "create", aliases: []string{"take", "new"}, usage: "create [--profile name]... [--alone] [--bare] [--to file]",
			about: "Create a full backup in a signed archive", flags: "alone bare", values: "to", lists: "profile", run: v.create},
		{name: "contents", usage: "contents [--profile name]... [--alone] [--bare]", about: "Preview the contents of a full backup",
			flags: "alone bare", lists: "profile", reads: true, run: v.contents},
		{name: "verify", aliases: []string{"check-archive"}, usage: "verify <archive|number>",
			about: "Verify an archive's signature and file integrity", reads: true, run: v.verify},
		{name: "restore", aliases: []string{"import"},
			usage: "restore <archive|number|file> [--profile name]... [--as name] [--alone|--common] [--trust]",
			about: "Restore an archive from this or another installation", flags: "alone common trust", values: "as", lists: "profile",
			here: true, run: v.restore},
		{name: "remove", aliases: []string{"rm", "delete"}, usage: "remove <archive|number>", about: "Delete an archive", here: true,
			run: v.remove},
		{name: "prune", usage: "prune [N]", about: "Delete older archives, keeping the newest N of each kind",
			here: true, run: v.prune},
		{name: "check", usage: "check", about: "Check all feature databases for corruption", reads: true, run: v.check},
		{name: "mend", aliases: []string{"repair"}, usage: "mend", about: "Repair damaged databases from the newest valid snapshot",
			here: true, run: v.mend},
	}
}

// guide formats the help text for command.
func (v *Verbs) guide(command string) string {
	lines := []string{"**/" + command + "**: " + map[string]string{Command: "full profile backups in signed archives.",
		SnapshotCommand: "quick snapshots of essential icebath state."}[command], ""}
	for _, one := range v.verbs(command) {
		lines = append(lines, fmt.Sprintf("  `%s`  %s", one.usage, one.about))
	}
	lines = append(lines, "", "Restoring, deleting, pruning, repairing, and creating with --to need one of icebath's own clients, not a "+
		"chat app.")
	return strings.Join(lines, "\n")
}

// Run parses and runs a /backup or /snapshot verb. Its answer and its error can name what an archive holds, which an archive from
// anywhere chooses, so both reach the caller without escape sequences, control characters, bidirectional controls or hidden tags.
func (v *Verbs) Run(ctx context.Context, from From, command, line string) (string, error) {
	said, err := v.run(ctx, from, command, line)
	if err != nil {
		err = errors.New(safetext.CleanText(err.Error()))
	}
	return safetext.CleanText(said), err
}

// run parses and runs a /backup or /snapshot verb.
func (v *Verbs) run(ctx context.Context, from From, command, line string) (string, error) {
	words, err := strs.Chat(line)
	if err != nil {
		return "", err
	}
	if len(words) > 0 && slash.Helping(words[0].Text) {
		return v.guide(command), nil
	}
	name, rest := "list", words
	if len(words) > 0 && !strings.HasPrefix(words[0].Text, "-") {
		name, rest = strings.ToLower(words[0].Text), words[1:]
	}
	var found *verb
	for _, one := range v.verbs(command) {
		if one.name == name || strs.Set(one.aliases...)[name] {
			found = &one
			break
		}
	}
	if found == nil {
		return "", slash.Wrong(command, "[list|create|restore|...]", fmt.Sprintf("%s is not a /%s verb. /%s help lists them.",
			strs.Typed(name), command, command))
	}
	if slash.Asked(rest, 0) {
		return "/" + command + " " + found.usage + "\n" + found.about + ".", nil
	}
	switch {
	case from.Scoped:
		return "", errors.New(Scoped)
	case from.Limited && !found.reads:
		return "", fmt.Errorf("Only command admins can run /%s %s here.", command, found.name)
	case found.here && !from.Here:
		return "", fmt.Errorf("/%s %s changes icebath's data and runs only in one of icebath's own clients, not from a chat app.",
			command, found.name)
	}
	given, err := slash.Parse(command, found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values, Lists: found.lists},
		line, rest)
	if err != nil {
		return "", err
	}
	switch {
	case given.Has("to") && !from.Here:
		// An archive holds every profile's data and keys, so a chat never chooses where on the server's computer one is written.
		return "", fmt.Errorf("/%s %s --to writes an archive of every profile to a path on the computer that runs icebath, so it runs "+
			"only in one of icebath's own clients, not from a chat app. Leave out --to to save it in the backup folder.", command,
			found.name)
	case found.name == "restore":
		// A restore writes back every setting, allowlist and key the archive holds, so a sender who may not lower a protection cannot
		// run one, as BackupService keeps Restore to CanLower.
		if why := tools.GuardOf(ctx); why != "" {
			return "", fmt.Errorf("/%s restore writes back settings, allowlists and keys that can turn on what was turned off, so it "+
				"was not run. %s", command, why)
		}
	}
	return found.run(&call{ctx: ctx, from: from, command: command, verb: *found, Given: given})
}

// size formats a byte count for display.
func size(n int64) string {
	return strs.Size(float64(n))
}

func (v *Verbs) archives(c *call) (string, error) {
	archives, err := v.backup.Archives()
	if err != nil {
		return "", err
	}
	lines := []string{"Archives in " + filepath.Clean(v.backup.Folder()) + ":"}
	if len(archives) == 0 {
		lines = append(lines, "No archives yet.")
	}
	for i, a := range archives {
		if a.Manifest == nil {
			lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, backup.Shown(a.Name()), backup.Shown(a.Problem)))
			continue
		}
		facts := []string{a.Modified.Format("2006-01-02 15:04"), reasonWords(a.Reason()), size(a.Size),
			strs.Count(len(a.Manifest.Profiles), "profile"), a.Signer.String()}
		if !a.Manifest.Secrets {
			facts = append(facts, "no keys")
		}
		if len(a.Manifest.Failed) > 0 {
			facts = append(facts, strs.Count(len(a.Manifest.Failed), "file")+" missing")
		}
		lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, backup.Shown(a.Name()), strings.Join(facts, " · ")))
	}
	lines = append(lines, "", v.schedule())
	return strings.Join(lines, "\n"), nil
}

// reasonWords returns a human-readable label for a backup trigger.
func reasonWords(reason string) string {
	switch reason {
	case backup.BySchedule:
		return "scheduled"
	case backup.ByUpdate:
		return "pre-update"
	case backup.ByRestore:
		return "pre-restore"
	}
	return "manual"
}

// schedule formats the current backup schedule status.
func (v *Verbs) schedule() string {
	next, on := v.backup.Next()
	if !on {
		return "Scheduled backups are off. Turn them on with /settings " + backupconfig.Schedule + "."
	}
	what := "a snapshot"
	if v.config.GetString(backupconfig.Schedule) == backupconfig.Full {
		what = "a full backup"
	}
	line := fmt.Sprintf("Scheduled to create %s every %s", what, strs.Span(v.config.GetDuration(backupconfig.Every)))
	if time.Until(next) > 0 {
		line += ", next in " + strs.About(time.Until(next))
	} else {
		line += ", due on the next scheduler tick"
	}
	if last, ok := v.backup.Last(); ok && last.Failure != "" {
		line += ". Last run failed: " + backup.Shown(last.Failure)
	}
	return strs.Sentence(line)
}

func (v *Verbs) create(c *call) (string, error) {
	made, err := v.backup.Create(c.ctx, backup.Ask{Profiles: c.All("profile"), Alone: c.Has("alone"), Bare: c.Has("bare"),
		Output: c.Value("to")}, nil)
	if err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("Saved %s: %s from %s, %s.", filepath.Clean(made.Path), strs.Count(len(made.Manifest.Members), "file"),
		strs.And(made.Manifest.Profiles), size(made.Size))}
	if !made.Manifest.Secrets {
		lines = append(lines, "Keys and passwords are excluded.")
	}
	if len(made.Manifest.Left) > 0 {
		lines = append(lines, "Excluded by settings: "+strs.And(made.Manifest.Left)+".")
	}
	if made.Incomplete() {
		lines = append(lines, "Backup is incomplete. "+strs.Count(len(made.Manifest.Failed), "file")+" could not be archived:")
		for _, failed := range made.Manifest.Failed {
			lines = append(lines, "  "+backup.Shown(failed))
		}
	}
	if len(made.Pruned) > 0 {
		lines = append(lines, "Pruned "+strs.Count(len(made.Pruned), "older archive")+".")
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) contents(c *call) (string, error) {
	contents, left, err := v.backup.Contents(backup.Ask{Profiles: c.All("profile"), Alone: c.Has("alone"), Bare: c.Has("bare")})
	if err != nil {
		return "", err
	}
	lines := []string{"A full backup would contain:"}
	var files int
	var bytes int64
	for _, one := range contents {
		lines = append(lines, fmt.Sprintf("  %s · %s · %s", one.Title, strs.Count(one.Files, "file"), size(one.Bytes)))
		files += one.Files
		bytes += one.Bytes
	}
	lines = append(lines, fmt.Sprintf("Total: %s, %s uncompressed.", strs.Count(files, "file"), size(bytes)))
	if len(left) > 0 {
		lines = append(lines, "Excluded by settings: "+strs.And(left)+".")
	}
	return strings.Join(lines, "\n"), nil
}

// named resolves the archive path from the first positional argument.
func (v *Verbs) named(c *call, why string) (string, error) {
	name, err := c.One(why)
	if err != nil {
		return "", err
	}
	return v.backup.Find(name)
}

func (v *Verbs) verify(c *call) (string, error) {
	path, err := v.named(c, "Specify an archive path or its number from /backup list.")
	if err != nil {
		return "", err
	}
	verdict, err := v.backup.Verify(c.ctx, path, nil)
	if err != nil {
		return "", err
	}
	return verdictText(filepath.Clean(path), verdict), nil
}

// verdictText formats archive verification results, each name in them made safe to show.
func verdictText(what string, verdict backup.Verdict) string {
	head := backup.Shown(what) + " contains " + strs.Count(len(verdict.Manifest.Members), "file") + " (" + verdict.Signer.String() + ")"
	if len(verdict.Problems) == 0 {
		return head + ". Every file is intact."
	}
	return head + ". Verification errors:\n" + strings.Join(backup.ShownAll(verdict.Problems), "\n")
}

func (v *Verbs) restore(c *call) (string, error) {
	path, err := v.named(c, "Specify an archive path or its number from /backup list.")
	if err != nil {
		return "", err
	}
	// Active sessions read restored files dynamically, so restore proceeds with Others enabled.
	return v.restoring(c, path, backup.Restoring{Profiles: c.All("profile"), As: c.Value("as"), Alone: c.Has("alone"),
		Common: c.Has("common"), Trust: c.Has("trust"), Others: true})
}

// restoring restores the backup at path and formats the outcome summary. A backup that is not signed by a trusted key is restored only
// with --trust, which the refusal names.
func (v *Verbs) restoring(c *call, path string, r backup.Restoring) (string, error) {
	outcome, err := v.backup.Restore(c.ctx, path, r, nil)
	if untrusted, ok := errors.AsType[*backup.UntrustedError](err); ok {
		return "", fmt.Errorf("%s Run the same /%s restore again with --trust added to restore it.", untrusted.Error(), c.command)
	}
	if err != nil {
		return "", err
	}
	return restoreText(outcome), nil
}

// restoreText formats a completed restore outcome for chat output. The names in it come from the backup, which an archive from
// anywhere chooses, so each line is made safe to show.
func restoreText(outcome backup.Outcome) string {
	parts := slices.Clone(outcome.Scope.Profiles)
	if outcome.Scope.Shared {
		parts = append(parts, "shared data")
	}
	lines := []string{fmt.Sprintf("Restored %s (%s).", strs.Count(outcome.Written, "file"), strs.And(parts))}
	if outcome.Undo != "" {
		lines = append(lines, "Previous files were saved to snapshot "+outcome.Undo+". Run /snapshot restore "+outcome.Undo+" to revert.")
	}
	lines = append(lines, backup.ShownAll(outcome.Fewer)...)
	if len(outcome.Failed) > 0 {
		lines = append(lines, strs.Count(len(outcome.Failed), "file")+" could not be written:")
		for _, failed := range outcome.Failed {
			lines = append(lines, "  "+backup.Shown(failed))
		}
	}
	local, relinked := backup.Relinked(outcome.Kept)
	if local > 0 {
		lines = append(lines, "Preserved "+strs.Count(local, "local file")+".")
	}
	if relinked != "" {
		lines = append(lines, relinked)
	}
	if len(outcome.Parked) > 0 {
		lines = append(lines, backup.Staging(len(outcome.Parked)))
		for _, parked := range outcome.Parked {
			lines = append(lines, "  "+backup.Staged(parked.Path, parked.Staged, parked.Reason))
		}
	}
	return strings.Join(lines, "\n")
}

func (v *Verbs) remove(c *call) (string, error) {
	path, err := v.named(c, "Specify an archive path or its number from /backup list.")
	if err != nil {
		return "", err
	}
	if err := v.backup.Remove(c.ctx, path); err != nil {
		return "", err
	}
	return "Removed " + backup.Shown(filepath.Clean(path)) + ".", nil
}

// counted parses an optional positive integer count argument, returning 0 if omitted.
func counted(c *call) (int, error) {
	if len(c.Words) == 0 {
		return 0, nil
	}
	n, err := strconv.Atoi(c.Words[0])
	if err != nil || n < 1 || len(c.Words) > 1 {
		return 0, c.Wrong("Specify a positive integer count of items to keep.")
	}
	return n, nil
}

func (v *Verbs) prune(c *call) (string, error) {
	keep, err := counted(c)
	if err != nil {
		return "", err
	}
	removed, err := v.backup.Prune(c.ctx, keep)
	if err != nil {
		return "", err
	}
	if len(removed) == 0 {
		return "No archives needed pruning.", nil
	}
	return "Pruned " + strs.Count(len(removed), "archive") + ".", nil
}

func (v *Verbs) check(c *call) (string, error) {
	found, err := v.backup.Check(c.ctx)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "All databases are intact.", nil
	}
	lines := []string{strs.Count(len(found), "database") + " failed the check:"}
	for _, d := range found {
		line := fmt.Sprintf("  %s (%s): %s", d.Title, backup.Shown(filepath.Clean(d.Path)), backup.Shown(d.Problem))
		if d.Copy != "" {
			line += " Snapshot " + d.Copy + " contains a valid copy."
		}
		lines = append(lines, line)
	}
	lines = append(lines, "Run /backup mend to restore damaged databases from the newest valid snapshot.")
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) mend(c *call) (string, error) {
	found, err := v.backup.Mend(c.ctx, nil)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "All databases are intact.", nil
	}
	var lines []string
	for _, d := range found {
		switch {
		case d.Restored != "":
			lines = append(lines, fmt.Sprintf("%s was damaged and restored from snapshot %s.", d.Title, d.Restored))
		default:
			lines = append(lines, fmt.Sprintf("%s is damaged and could not be restored: %s", d.Title, backup.Shown(d.Failure)))
		}
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) snapshots(c *call) (string, error) {
	snapshots, err := v.backup.Snapshots()
	if err != nil {
		return "", err
	}
	if len(snapshots) == 0 {
		return "No snapshots yet.", nil
	}
	lines := []string{"Snapshots (newest first):"}
	for i, s := range snapshots {
		if s.Manifest == nil {
			lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, backup.Shown(s.ID), backup.Shown(s.Problem)))
			continue
		}
		facts := []string{reasonWords(s.Manifest.Reason), strs.Count(len(s.Manifest.Members), "file"), size(s.Manifest.Bytes())}
		if len(s.Manifest.Failed) > 0 {
			facts = append(facts, strs.Count(len(s.Manifest.Failed), "file")+" missing")
		}
		lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, backup.Shown(s.ID), strings.Join(facts, " · ")))
	}
	lines = append(lines, "", "Run /snapshot restore <number> to restore a snapshot.")
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) snapshot(c *call) (string, error) {
	id, err := v.backup.Snapshot(c.ctx, c.Rest(0))
	if err != nil {
		return "", err
	}
	if id == "" {
		return "No files to snapshot.", nil
	}
	return "Created snapshot " + id + ". Run /snapshot restore " + id + " to restore it.", nil
}

func (v *Verbs) restoreSnapshot(c *call) (string, error) {
	why := "Specify a snapshot ID or its number from /snapshot list."
	if snapshots, err := v.backup.Snapshots(); err == nil && len(snapshots) > 0 && len(c.Words) == 0 {
		why += " The most recent snapshot is " + snapshots[0].ID + "."
	}
	name, err := c.One(why)
	if err != nil {
		return "", err
	}
	dir, err := v.backup.FindSnapshot(name)
	if err != nil {
		return "", err
	}
	return v.restoring(c, dir, backup.Restoring{Profiles: c.All("profile"), As: c.Value("as"), Alone: c.Has("alone"),
		Common: c.Has("common"), Trust: c.Has("trust"), Others: true})
}

func (v *Verbs) pruneSnapshots(c *call) (string, error) {
	keep, err := counted(c)
	if err != nil {
		return "", err
	}
	removed, err := v.backup.PruneSnapshots(c.ctx, keep)
	if err != nil {
		return "", err
	}
	if keep == 0 {
		keep = v.config.GetInt(backupconfig.Snapshots)
	}
	return fmt.Sprintf("Removed %s, keeping the newest %d.", strs.Count(removed, "snapshot"), keep), nil
}

func (v *Verbs) removeSnapshot(c *call) (string, error) {
	name, err := c.One("Specify a snapshot ID or its number from /snapshot list.")
	if err != nil {
		return "", err
	}
	dir, err := v.backup.FindSnapshot(name)
	if err != nil {
		return "", err
	}
	if err := v.backup.RemoveSnapshot(c.ctx, dir); err != nil {
		return "", err
	}
	return "Deleted snapshot " + name + ".", nil
}
