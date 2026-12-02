package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/backup"
	backupconfig "github.com/nickheyer/icebath/v2/internal/backup/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/slash"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The words of /backup and /snapshot as the slash commands run them, answered in text a person reads
type Verbs struct {
	config *config.Config
	backup *backup.Backup
}

// Who runs words of /backup or /snapshot
type From struct {
	// A person a chat app limits to some of its commands, who only reads
	Limited bool
	// Typed at this computer, in a session of the terminal app: where backups are restored, removed and repaired, which writes over what
	// every profile keeps
	Here bool
}

// The commands the verbs answer
const (
	Command         = "backup"
	SnapshotCommand = "snapshot"
)

// A verb of a command: its name and those it also answers to, what it takes, what of it a person may do where, and what it does
type verb struct {
	name    string
	aliases []string
	usage   string
	about   string
	// Options that stand alone, that take one value, and that take one each time they are given
	flags, values, lists string
	// It only reads, so anyone who may run the command runs it
	reads bool
	// It writes over what every profile keeps, so it runs only at this computer
	here bool
	run  func(c *call) (string, error)
}

// One run of a verb
type call struct {
	ctx  context.Context
	from From
	verb verb
	slash.Given
}

// The verbs of each command
func (v *Verbs) verbs(command string) []verb {
	if command == SnapshotCommand {
		return []verb{
			{name: "list", aliases: []string{"ls"}, usage: "list", about: "The snapshots kept, the newest first", reads: true, run: v.snapshots},
			{name: "create", aliases: []string{"take", "new"}, usage: "create [label]", about: "Take a snapshot of every profile",
				run: v.snapshot},
			{name: "restore", usage: "restore <id|number> [--profile name]… [--alone|--common]", about: "Write a snapshot back",
				flags: "alone common", lists: "profile", here: true, run: v.restoreSnapshot},
			{name: "prune", usage: "prune [N]", about: "Keep the newest N snapshots, as many as the settings keep with none", here: true,
				run: v.pruneSnapshots},
			{name: "remove", aliases: []string{"rm", "delete"}, usage: "remove <id|number>", about: "Remove a snapshot", here: true,
				run: v.removeSnapshot},
		}
	}
	return []verb{
		{name: "list", aliases: []string{"ls"}, usage: "list", about: "The archives kept, the newest first, and the schedule", reads: true,
			run: v.archives},
		{name: "create", aliases: []string{"take", "new"}, usage: "create [--profile name]… [--alone] [--bare] [--to file]",
			about: "Take a full backup into one signed archive", flags: "alone bare", values: "to", lists: "profile", run: v.create},
		{name: "contents", usage: "contents [--profile name]… [--alone] [--bare]", about: "What a full backup would hold now",
			flags: "alone bare", lists: "profile", reads: true, run: v.contents},
		{name: "verify", aliases: []string{"check-archive"}, usage: "verify <archive|number>",
			about: "Check an archive: who signed it and every file it holds", reads: true, run: v.verify},
		{name: "restore", aliases: []string{"import"},
			usage: "restore <archive|number|file> [--profile name]… [--as name] [--alone|--common] [--trust]",
			about: "Write an archive back, of this installation or another", flags: "alone common trust", values: "as", lists: "profile",
			here: true, run: v.restore},
		{name: "remove", aliases: []string{"rm", "delete"}, usage: "remove <archive|number>", about: "Remove an archive", here: true,
			run: v.remove},
		{name: "prune", usage: "prune [N]", about: "Keep the newest N archives of each kind, as many as the settings keep with none",
			here: true, run: v.prune},
		{name: "check", usage: "check", about: "Check every database the features keep", reads: true, run: v.check},
		{name: "mend", aliases: []string{"repair"}, usage: "mend", about: "Restore each damaged database from the newest good snapshot",
			here: true, run: v.mend},
	}
}

// What the command answers to help
func (v *Verbs) guide(command string) string {
	lines := []string{"**/" + command + "**: " + map[string]string{Command: "full backups of every profile into signed archives.",
		SnapshotCommand: "quick snapshots of what icebath can't work without."}[command], ""}
	for _, one := range v.verbs(command) {
		lines = append(lines, fmt.Sprintf("  `%s`  %s", one.usage, one.about))
	}
	lines = append(lines, "", "Restoring, removing, pruning and repairing are done at this computer, in the terminal app.")
	return strings.Join(lines, "\n")
}

// Runs the line of the command for who typed it: what it answered, or an error the person reads
func (v *Verbs) Run(ctx context.Context, from From, command, line string) (string, error) {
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
		return "", slash.Wrong(command, "[list|create|restore|…]", fmt.Sprintf("%s is no verb of /%s. /%s help lists them.", strs.Typed(name),
			command, command))
	}
	if slash.Asked(rest, 0) {
		return "/" + command + " " + found.usage + "\n" + found.about + ".", nil
	}
	switch {
	case from.Limited && !found.reads:
		return "", fmt.Errorf("Only the command admins may run /%s %s here.", command, found.name)
	case found.here && !from.Here:
		return "", fmt.Errorf("/%s %s writes over what icebath keeps, so it is done at this computer: in a session of the terminal app, or "+
			"on the Backups screen.", command, found.name)
	}
	given, err := slash.Parse(command, found.name, found.usage, slash.Options{Flags: found.flags, Values: found.values, Lists: found.lists},
		line, rest)
	if err != nil {
		return "", err
	}
	return found.run(&call{ctx: ctx, from: from, verb: *found, Given: given})
}

// Text of a count of bytes
func size(n int64) string {
	return strs.Size(float64(n))
}

func (v *Verbs) archives(c *call) (string, error) {
	archives, err := v.backup.Archives()
	if err != nil {
		return "", err
	}
	lines := []string{"Archives in " + fsx.Tilde(v.backup.Folder()) + ":"}
	if len(archives) == 0 {
		lines = append(lines, "None yet. /backup create takes one.")
	}
	for i, a := range archives {
		if a.Manifest == nil {
			lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, a.Name(), a.Problem))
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
		lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, a.Name(), strings.Join(facts, " · ")))
	}
	lines = append(lines, "", v.schedule())
	return strings.Join(lines, "\n"), nil
}

// Words of why a backup was taken
func reasonWords(reason string) string {
	switch reason {
	case backup.BySchedule:
		return "on the schedule"
	case backup.ByUpdate:
		return "before an update"
	case backup.ByRestore:
		return "before a restore"
	}
	return "by hand"
}

// A line of how the schedule stands
func (v *Verbs) schedule() string {
	next, on := v.backup.Next()
	if !on {
		return "Nothing is taken on a schedule. Turn it on under Backups in /settings."
	}
	what := "a snapshot"
	if v.config.GetString(backupconfig.Schedule) == backupconfig.Full {
		what = "a full backup"
	}
	line := fmt.Sprintf("The schedule takes %s every %s", what, strs.Span(v.config.GetDuration(backupconfig.Every)))
	if time.Until(next) > 0 {
		line += ", next in " + strs.About(time.Until(next))
	} else {
		line += ", next as soon as icebath runs its schedules"
	}
	if last, ok := v.backup.Last(); ok && last.Failure != "" {
		line += ". The last one failed: " + last.Failure
	}
	return strs.Sentence(line)
}

func (v *Verbs) create(c *call) (string, error) {
	made, err := v.backup.Create(c.ctx, backup.Ask{Profiles: c.All("profile"), Alone: c.Has("alone"), Bare: c.Has("bare"),
		Output: c.Value("to")}, nil)
	if err != nil {
		return "", err
	}
	lines := []string{fmt.Sprintf("Saved %s: %s of %s, %s.", fsx.Tilde(made.Path), strs.Count(len(made.Manifest.Members), "file"),
		strs.And(made.Manifest.Profiles), size(made.Size))}
	if !made.Manifest.Secrets {
		lines = append(lines, "It holds no keys or passwords.")
	}
	if len(made.Manifest.Left) > 0 {
		lines = append(lines, "Left out as the settings say: "+strs.And(made.Manifest.Left)+".")
	}
	if made.Incomplete() {
		lines = append(lines, "It holds less than it should. "+strs.Count(len(made.Manifest.Failed), "file")+" could not be taken: "+
			strings.Join(made.Manifest.Failed[:min(5, len(made.Manifest.Failed))], "; ")+".")
	}
	if len(made.Pruned) > 0 {
		lines = append(lines, "Removed "+strs.Count(len(made.Pruned), "older archive")+" past those kept.")
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) contents(c *call) (string, error) {
	contents, left, err := v.backup.Contents(backup.Ask{Profiles: c.All("profile"), Alone: c.Has("alone"), Bare: c.Has("bare")})
	if err != nil {
		return "", err
	}
	lines := []string{"A full backup would hold:"}
	var files int
	var bytes int64
	for _, one := range contents {
		lines = append(lines, fmt.Sprintf("  %s · %s · %s", one.Title, strs.Count(one.Files, "file"), size(one.Bytes)))
		files += one.Files
		bytes += one.Bytes
	}
	lines = append(lines, fmt.Sprintf("In all %s, %s before compression.", strs.Count(files, "file"), size(bytes)))
	if len(left) > 0 {
		lines = append(lines, "Left out as the settings say: "+strs.And(left)+".")
	}
	return strings.Join(lines, "\n"), nil
}

// The archive the verb's first word names
func (v *Verbs) named(c *call, why string) (string, error) {
	name, err := c.One(why)
	if err != nil {
		return "", err
	}
	return v.backup.Find(name)
}

func (v *Verbs) verify(c *call) (string, error) {
	path, err := v.named(c, "Name the archive, by its file or its number in /backup list.")
	if err != nil {
		return "", err
	}
	verdict, err := v.backup.Verify(c.ctx, path, nil)
	if err != nil {
		return "", err
	}
	return verdictText(fsx.Tilde(path), verdict), nil
}

// What a verification found, in words
func verdictText(what string, verdict backup.Verdict) string {
	head := what + " holds " + strs.Count(len(verdict.Manifest.Members), "file") + ", " + verdict.Signer.String()
	if len(verdict.Problems) == 0 {
		return head + ". Each file is as it was taken."
	}
	return head + ". It is not whole:\n" + strings.Join(verdict.Problems[:min(10, len(verdict.Problems))], "\n")
}

func (v *Verbs) restore(c *call) (string, error) {
	path, err := v.named(c, "Name the archive, by its file or its number in /backup list.")
	if err != nil {
		return "", err
	}
	// A session of the terminal app is itself a window on the profiles, so the restore goes on past the windows, which read the restored
	// files as they go on
	return v.restoring(c, path, backup.Restoring{Profiles: c.All("profile"), As: c.Value("as"), Alone: c.Has("alone"),
		Common: c.Has("common"), Trust: c.Has("trust"), Others: true})
}

// Restores the backup at the path and says what came of it
func (v *Verbs) restoring(c *call, path string, r backup.Restoring) (string, error) {
	outcome, err := v.backup.Restore(c.ctx, path, r, nil)
	if untrusted, ok := errors.AsType[*backup.UntrustedError](err); ok {
		return "", errors.New(untrusted.Error() + " Add --trust to the command to restore it.")
	}
	if err != nil {
		return "", err
	}
	parts := slices.Clone(outcome.Scope.Profiles)
	if outcome.Scope.Shared {
		parts = append(parts, "what every profile shares")
	}
	lines := []string{fmt.Sprintf("Restored %s of %s.", strs.Count(outcome.Written, "file"), strs.And(parts))}
	if outcome.Undo != "" {
		lines = append(lines, "What it wrote over is in the snapshot "+outcome.Undo+": /snapshot restore "+outcome.Undo+" brings it back.")
	}
	lines = append(lines, outcome.Fewer...)
	if len(outcome.Failed) > 0 {
		lines = append(lines, strs.Count(len(outcome.Failed), "file")+" could not be written: "+
			strings.Join(outcome.Failed[:min(5, len(outcome.Failed))], "; ")+".")
	}
	if len(outcome.Kept) > 0 {
		lines = append(lines, "Kept this computer's own of "+strs.Count(len(outcome.Kept), "file")+", such as locks.")
	}
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) remove(c *call) (string, error) {
	path, err := v.named(c, "Name the archive, by its file or its number in /backup list.")
	if err != nil {
		return "", err
	}
	if err := v.backup.Remove(c.ctx, path); err != nil {
		return "", err
	}
	return "Removed " + fsx.Tilde(path) + ".", nil
}

// The count the verb's only word gives, zero when it has none
func counted(c *call) (int, error) {
	if len(c.Words) == 0 {
		return 0, nil
	}
	n, err := strconv.Atoi(c.Words[0])
	if err != nil || n < 1 || len(c.Words) > 1 {
		return 0, c.Wrong("Give how many to keep, a whole number from 1.")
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
		return "No archive was past those kept.", nil
	}
	return "Removed " + strs.Count(len(removed), "archive") + " past those kept.", nil
}

func (v *Verbs) check(c *call) (string, error) {
	found, err := v.backup.Check(c.ctx)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "Every database the features keep is whole.", nil
	}
	lines := []string{strs.Count(len(found), "database") + " failed the check:"}
	for _, d := range found {
		line := fmt.Sprintf("  %s (%s): %s", d.Title, fsx.Tilde(d.Path), d.Problem)
		if d.Copy != "" {
			line += " The snapshot " + d.Copy + " holds a good copy."
		}
		lines = append(lines, line)
	}
	lines = append(lines, "/backup mend restores each from the newest snapshot holding a good copy.")
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) mend(c *call) (string, error) {
	found, err := v.backup.Mend(c.ctx, nil)
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "Every database the features keep is whole.", nil
	}
	var lines []string
	for _, d := range found {
		switch {
		case d.Restored != "":
			lines = append(lines, fmt.Sprintf("%s was damaged and is restored from the snapshot %s.", d.Title, d.Restored))
		default:
			lines = append(lines, fmt.Sprintf("%s is damaged and could not be restored: %s", d.Title, d.Failure))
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
		return "No snapshots yet. /snapshot create takes one.", nil
	}
	lines := []string{"Snapshots, the newest first:"}
	for i, s := range snapshots {
		if s.Manifest == nil {
			lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, s.ID, s.Problem))
			continue
		}
		facts := []string{reasonWords(s.Manifest.Reason), strs.Count(len(s.Manifest.Members), "file"), size(s.Manifest.Bytes())}
		if len(s.Manifest.Failed) > 0 {
			facts = append(facts, strs.Count(len(s.Manifest.Failed), "file")+" missing")
		}
		lines = append(lines, fmt.Sprintf("%d. %s · %s", i+1, s.ID, strings.Join(facts, " · ")))
	}
	lines = append(lines, "", "/snapshot restore <number> writes one back.")
	return strings.Join(lines, "\n"), nil
}

func (v *Verbs) snapshot(c *call) (string, error) {
	id, err := v.backup.Snapshot(c.ctx, c.Rest(0))
	if err != nil {
		return "", err
	}
	if id == "" {
		return "There was nothing to take a snapshot of.", nil
	}
	return "Took the snapshot " + id + ". /snapshot restore " + id + " brings it back.", nil
}

func (v *Verbs) restoreSnapshot(c *call) (string, error) {
	name, err := c.One("Name the snapshot, by its id or its number in /snapshot list.")
	if err != nil {
		return "", err
	}
	dir, err := v.backup.FindSnapshot(name)
	if err != nil {
		return "", err
	}
	return v.restoring(c, dir, backup.Restoring{Profiles: c.All("profile"), Alone: c.Has("alone"), Common: c.Has("common"), Others: true})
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
	name, err := c.One("Name the snapshot, by its id or its number in /snapshot list.")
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
	return "Removed the snapshot " + name + ".", nil
}
