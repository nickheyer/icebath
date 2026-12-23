package checkpoints

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Entry describes a single project snapshot.
type Entry struct {
	Hash   string
	Short  string
	When   time.Time
	Reason string
	// Diff stats against the previous snapshot.
	Files, Insertions, Deletions int
}

var (
	shortstatFiles      = lazyRegexp(`(\d+) file`)
	shortstatInsertions = lazyRegexp(`(\d+) insertion`)
	shortstatDeletions  = lazyRegexp(`(\d+) deletion`)
	commitHash          = lazyRegexp(`\A[0-9a-fA-F]{4,64}\n?\z`)
)

// snapshotLine marks commit header lines in git log output to separate them from shortstat lines.
const snapshotLine = "\x00"

// List returns up to MaxSnapshots entries for dir, newest first, including diff stats against the prior snapshot.
func (s *Store) List(ctx context.Context, dir string) []Entry {
	wd := fsx.Written(dir)
	if !s.made() {
		return nil
	}
	allowed := step{allowed: []int{128, 129}}
	name, limit := ref(hash(wd)), strconv.Itoa(s.snapshots)
	if ok, out, _ := s.run(ctx, wd, allowed, "log", name, "--format=%x00%H|%h|%aI|%P|%s", "--shortstat", "-n", limit); ok {
		return s.changes(ctx, wd, out)
	}
	if ctx.Err() != nil {
		return nil
	}
	ok, out, _ := s.run(ctx, wd, allowed, "log", name, "--format=%H|%h|%aI|%s", "-n", limit)
	if !ok || out == "" {
		return nil
	}
	var entries []Entry
	for _, line := range strings.Split(out, "\n") {
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			continue
		}
		entry := snapshot(parts[0], parts[1], parts[2], parts[3])
		s.measure(ctx, wd, &entry)
		entries = append(entries, entry)
	}
	return entries
}

// snapshot builds an Entry from commit header fields before diff stats are populated.
func snapshot(sha, brief, when, reason string) Entry {
	at, _ := time.Parse(time.RFC3339, when)
	return Entry{Hash: sha, Short: brief, When: at, Reason: reason}
}

// changes parses git log output with shortstat lines into Entry slices.
func (s *Store) changes(ctx context.Context, wd, out string) []Entry {
	var entries []Entry
	// Index of the Entry expecting the next shortstat line, or -1.
	at := -1
	for _, line := range strings.Split(out, "\n") {
		if head, ok := strings.CutPrefix(line, snapshotLine); ok {
			at = -1
			parts := strings.SplitN(head, "|", 5)
			if len(parts) != 5 {
				continue
			}
			entry := snapshot(parts[0], parts[1], parts[2], parts[4])
			parents := strings.Fields(parts[3])
			if len(parents) > 1 {
				s.measure(ctx, wd, &entry)
			}
			entries = append(entries, entry)
			if len(parents) == 1 {
				at = len(entries) - 1
			}
			continue
		}
		if at >= 0 && strings.TrimSpace(line) != "" {
			shortstat(&entries[at], line)
			at = -1
		}
	}
	return entries
}

// measure populates diff stats for entry against its first parent using git diff.
func (s *Store) measure(ctx context.Context, wd string, entry *Entry) {
	if ok, stat, _ := s.run(ctx, wd, step{allowed: []int{128, 129}}, "diff", "--shortstat", entry.Hash+"~1", entry.Hash); ok && stat != "" {
		shortstat(entry, stat)
	}
}

// shortstat parses git --shortstat counts into entry.
func shortstat(entry *Entry, stat string) {
	for _, field := range []struct {
		pattern *regexp.Regexp
		into    *int
	}{{shortstatFiles(), &entry.Files}, {shortstatInsertions(), &entry.Insertions}, {shortstatDeletions(), &entry.Deletions}} {
		if m := field.pattern.FindStringSubmatch(stat); m != nil {
			*field.into, _ = strconv.Atoi(m[1])
		}
	}
}

// Snapshots returns up to MaxSnapshots commit hashes for dir, newest first.
func (s *Store) Snapshots(ctx context.Context, dir string) []string {
	wd := fsx.Written(dir)
	if !s.made() {
		return nil
	}
	ok, out, _ := s.run(ctx, wd, step{allowed: []int{128, 129}}, "log", ref(hash(wd)), "--format=%H", "-n", strconv.Itoa(s.snapshots))
	if !ok || out == "" {
		return nil
	}
	return strings.Split(out, "\n")
}

// Resolve resolves reference to a checkpoint hash for dir via Pick, listing snapshots only when reference is numeric.
func (s *Store) Resolve(ctx context.Context, dir, reference string) (string, error) {
	if _, ok := numbered(reference); !ok {
		return reference, nil
	}
	return Pick(s.Snapshots(ctx, dir), reference)
}

// Pick resolves reference against newest-first hashes. A positive integer without a leading zero selects the 1-based snapshot index.
// Any other numeric value that looks like a hex commit hash is returned unchanged, as are non-numeric references.
func Pick(hashes []string, reference string) (string, error) {
	number, ok := numbered(reference)
	if !ok {
		return reference, nil
	}
	digits := strings.ReplaceAll(strings.TrimSpace(reference), "_", "")
	if number >= 1 && number <= len(hashes) && !strings.HasPrefix(digits, "0") {
		return hashes[number-1], nil
	}
	if trimmed := strings.TrimSpace(reference); commitHash().MatchString(trimmed) {
		return trimmed, nil
	}
	return "", fmt.Errorf("There is no checkpoint with that number. Use a number from 1 to %s.", strs.Number(float64(len(hashes))))
}

// numbered parses a snapshot index with optional underscores, returning false if non-numeric.
func numbered(reference string) (int, bool) {
	number, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(reference), "_", ""))
	return number, err == nil
}

// current maps sha to its current commit hash in wd's checkpoint history. If sha is still reachable from the project ref it is returned
// directly. If pruning replayed sha into a new commit, current checks the alias map and falls back to the newest commit with the same
// tree hash. Unmatched hashes are returned unchanged.
func (s *Store) current(wd, sha string) string {
	project := hash(wd)
	name := ref(project)
	if ok, _, _ := s.git(wd, step{allowed: []int{1, 128}}, "merge-base", "--is-ancestor", sha, name); ok {
		return sha
	}
	if now := s.aliased(project, sha); now != "" {
		return now
	}
	ok, tree, _ := s.git(wd, step{allowed: []int{1, 128}}, "rev-parse", "--verify", "--quiet", sha+"^{tree}")
	if !ok || tree == "" {
		return sha
	}
	ok, listed, _ := s.git(wd, step{allowed: []int{128}}, "log", name, "--format=%H %T")
	if !ok {
		return sha
	}
	for _, line := range strings.Split(listed, "\n") {
		if commit, files, found := strings.Cut(line, " "); found && files == tree {
			return commit
		}
	}
	return sha
}

// checkHash validates a checkpoint commit hash.
func checkHash(sha string) error {
	switch {
	case strings.TrimSpace(sha) == "":
		return errors.New("No checkpoint was specified.")
	case strings.HasPrefix(sha, "-"):
		return fmt.Errorf("%q is not a valid checkpoint ID (cannot start with -).", sha)
	case !commitHash().MatchString(sha):
		return fmt.Errorf("%q is not a valid checkpoint. Use its number, or 4 to 64 hex characters from its ID.", sha)
	}
	return nil
}

// checkFile validates that file is a literal relative path within wd.
func checkFile(file, wd string) error {
	switch {
	case strings.TrimSpace(file) == "":
		return errors.New("No file was specified.")
	case filepath.IsAbs(file):
		return fmt.Errorf("%q is an absolute path. Use a path relative to the project directory.", file)
	}
	if !fsx.Within(fsx.Resolved(wd+string(filepath.Separator)+file), wd) {
		return fmt.Errorf("%q resolves outside the project directory.", file)
	}
	return nil
}

// Diff stores diff statistics and patch output between a snapshot and the working tree.
type Diff struct {
	Stat  string
	Patch string
	// Oldest retained snapshot hash used as the session baseline.
	Baseline string
	// True when no files differ.
	Empty bool
}

// Diff computes diff statistics and patch output between sha and the current working tree.
func (s *Store) Diff(ctx context.Context, dir, sha string) (*Diff, error) {
	release, err := lock(ctx, s.base)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := checkHash(sha); err != nil {
		return nil, err
	}
	wd := fsx.Written(dir)
	if !s.made() {
		return nil, errors.New("This directory has no checkpoints yet.")
	}
	sha = s.current(wd, sha)
	ok, _, _ := s.run(ctx, wd, step{allowed: []int{128}}, "cat-file", "-t", sha)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("Checkpoint %s not found.", sha)
	}
	// Stages the working tree into an isolated index and object directory so computing a diff never mutates the main store or project index.
	folder, at, err := s.apart()
	if err == nil {
		defer removeTree(folder)
		err = s.copyIndex(ctx, wd, at.index)
	}
	if ended := ctx.Err(); ended != nil {
		return nil, ended
	}
	if err != nil {
		return nil, fmt.Errorf("Could not compute changes since checkpoint %s: %s. Check that %s is writable.", short(sha),
			strs.Line(err.Error()), s.base)
	}
	// Unreadable files stay at their indexed versions while everything else stages. Any other error must fail so we do not show a stale diff.
	if ok, _, errs := s.add(ctx, wd, at, fenced(linked(ctx, wd))); !ok {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		log.Warn().Str("directory", wd).Str("reason", errs).Msg("Diff could not stage working tree files")
		return nil, fmt.Errorf("Could not read the files in %s to compute changes since checkpoint %s. Check that every file there is readable "+
			"and %s is writable.", wd, short(sha), s.base)
	}
	okStat, stat, _ := s.run(ctx, wd, at, "diff", "--stat", sha, "--cached")
	okPatch, patch, _ := s.run(ctx, wd, at, "diff", sha, "--cached", "--no-color")
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !okStat && !okPatch {
		return nil, errors.New("Could not compute diff.")
	}
	diff := &Diff{}
	if okStat {
		diff.Stat = stat
	}
	if okPatch {
		diff.Patch = patch
	}
	diff.Empty = diff.Stat == "" && diff.Patch == ""
	return diff, nil
}

// SessionDiff computes the diff between the oldest retained snapshot and the working tree.
func (s *Store) SessionDiff(dir string) (*Diff, error) {
	return s.SessionDiffContext(context.Background(), dir)
}

// SessionDiffContext behaves like SessionDiff and respects ctx cancellation.
func (s *Store) SessionDiffContext(ctx context.Context, dir string) (*Diff, error) {
	hashes := s.Snapshots(ctx, dir)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(hashes) == 0 {
		return &Diff{Empty: true}, nil
	}
	baseline := hashes[len(hashes)-1]
	diff, err := s.Diff(ctx, dir, baseline)
	if err != nil {
		return nil, err
	}
	diff.Baseline = baseline
	return diff, nil
}

// Restored summarizes the outcome of a Store.Restore operation.
type Restored struct {
	// Short hash and reason of the target snapshot.
	To     string
	Reason string
	// Project directory and optional single file restored.
	Directory string
	File      string
	// True if user-edited files were preserved using the agent write ledger.
	Safe bool
	// Restored paths, plus paths skipped to preserve user edits or unsaved files.
	Files []string
	Edits []string
	// Paths skipped because they exceed the size limit or were excluded as oversize or unreadable when the checkpoint was taken.
	Oversize []string
	// Paths that could not be deleted during restore.
	FailedDeletes []string
	// Paths skipped because a symlink, junction, or mount point sits at or above them.
	Linked []string
	// Paths deleted because they were not in the target checkpoint (also listed in Files during a safe restore).
	Deleted []string
	// Short hash of the pre-restore safety checkpoint for undoing the restore (empty when nothing changed).
	Safety string
}

// Restore reverts dir (or a single file/folder when file is set) to sha after taking a safety snapshot, removing files absent from sha.
// When safe is true, user-edited files are preserved. Paths at or below a symlink, junction, or mount point are skipped and reported in
// Linked. Paths excluded from sha when it was taken (oversize or unreadable) are kept and reported in Oversize. Restores touching nested
// git repositories are refused because checkpoints do not capture their contents, while sibling paths remain restorable. If restoring
// would overwrite or delete unsaved files, a safe restore keeps them while a full restore aborts without changes. If nothing changes, the
// safety snapshot is rolled back so checkpoint numbers stay intact. If checkout fails, modified files are rolled back to the safety snapshot.
func (s *Store) Restore(dir, sha, file string, safe bool) (*Restored, error) {
	release, err := lock(context.Background(), s.base)
	if err != nil {
		return nil, err
	}
	defer release()
	if err := checkHash(sha); err != nil {
		return nil, err
	}
	wd := fsx.Written(dir)
	if file != "" {
		if err := checkFile(file, wd); err != nil {
			return nil, err
		}
	}
	if !s.made() {
		return nil, errors.New("This directory has no checkpoints yet.")
	}
	sha = s.current(wd, sha)
	if ok, _, _ := s.git(wd, step{allowed: []int{128}}, "cat-file", "-t", sha); !ok {
		return nil, fmt.Errorf("Checkpoint %s not found.", sha)
	}
	ok, tree, errs := s.git(wd, step{}, "ls-tree", "-r", "-z", sha)
	if !ok {
		return nil, errors.New("Could not read checkpoint: " + errs)
	}
	targetTree := treeFiles(tree)
	// On case-folding filesystems, the checkpoint, index, and disk may use different casing for the same file.
	folding := folds(wd)
	// Refuse restores targeting nested git repositories because checkpoints only record gitlinks, not their contents.
	nested := names(folding)
	for _, repo := range gitlinks(tree) {
		nested.add(repo)
	}
	requested := "."
	if file != "" {
		requested = within(wd, file)
	}
	if reached := nested.around(requested); len(reached) > 0 {
		return nil, errors.New(unrestorable(reached, file))
	}
	restored := &Restored{To: short(sha), Reason: s.why(wd, sha), Directory: wd, File: file}
	var plan []string
	if safe && file == "" {
		restore, kept, known, err := s.plan(wd, sha)
		if err != nil {
			return nil, err
		}
		if known {
			restored.Safe, restored.Edits, plan = true, kept, restore
			// Nothing restorable: every changed file was either user-edited or exceeds the checkpoint size limit.
			if !slices.ContainsFunc(plan, func(rel string) bool { return !s.oversize(filepath.Join(wd, filepath.FromSlash(rel))) }) {
				restored.Oversize = plan
				return restored, nil
			}
		}
	}
	// Perform removals through os.Root so paths can never escape the project directory.
	folder, err := os.OpenRoot(wd)
	if err != nil {
		log.Warn().Err(err).Str("directory", wd).Msg("Restore could not open project folder")
		return nil, fmt.Errorf("Could not open %s, so nothing was restored. Check that the folder exists and is writable.", wd)
	}
	defer folder.Close()
	project := hash(wd)
	index, name := s.index(project), ref(project)
	before := s.tip(wd, name)
	safety, skipped, err := s.take(context.Background(), wd, "before restoring "+short(sha), true)
	if err != nil {
		return nil, err
	}
	// Abort if the safety snapshot failed so overwritten or deleted files are never lost.
	if skipped != "" {
		return nil, fmt.Errorf("Could not save a safety checkpoint for %s first, so nothing was restored. %s", wd, skipped)
	}
	// The project index now matches the safety snapshot, listing only saved files under real directories (git skips symlinks and junctions).
	ok, listing, errs := s.git(wd, step{index: index}, "ls-files", "-z")
	if !ok {
		s.unsave(wd, index, name, before, safety)
		return nil, errors.New("Could not list the files in the safety checkpoint, so nothing was restored. " +
			strs.Full(cmp.Or(errs, "Git did not return an error message.")))
	}
	target, saved := names(folding), names(folding)
	for rel := range targetTree {
		target.add(rel)
	}
	for _, rel := range strings.Split(listing, "\x00") {
		if rel != "" {
			saved.add(rel)
		}
	}
	// Files excluded when sha was taken existed at that point, so do not delete whatever is currently at those paths.
	unheld := names(folding)
	for _, rel := range s.unheld(wd, sha) {
		unheld.add(rel)
	}
	// Identify oversize files absent from the target checkpoint so they are preserved and reported instead of deleted.
	huge := names(folding)
	if !restored.Safe {
		large, err := s.large(wd, index)
		if err != nil {
			s.unsave(wd, index, name, before, safety)
			return nil, errors.New("Could not list files over the checkpoint size limit, so nothing was restored. " + err.Error())
		}
		for _, rel := range large {
			if !target.has(rel) {
				huge.add(rel)
			}
		}
	}
	// Partition target paths to check out and extra paths to remove. Safe restores report paths using plan's spelling.
	var checkout, absent []string
	planned := map[string]string{}
	switch {
	case restored.Safe:
		for _, rel := range plan {
			spelled, held := target.name(filepath.ToSlash(rel))
			switch {
			case held:
				if _, seen := planned[spelled]; !seen {
					planned[spelled] = rel
					checkout = append(checkout, spelled)
				}
			case s.oversize(filepath.Join(wd, filepath.FromSlash(rel))):
				restored.Oversize = append(restored.Oversize, rel)
			default:
				absent = append(absent, rel)
			}
		}
	case file != "":
		checkout = target.matching(requested)
		// Remove extra files saved in the safety snapshot under file that are absent from the target checkpoint.
		for _, rel := range saved.matching(requested) {
			if !target.has(rel) {
				absent = append(absent, rel)
			}
		}
		restored.Oversize = append(restored.Oversize, huge.matching(requested)...)
		// Still inspect requested when absent from all sets (for example beneath a symlink) so Restore can report why it was skipped.
		if len(checkout) == 0 && len(absent) == 0 && len(restored.Oversize) == 0 {
			absent = []string{requested}
		}
	default:
		checkout = slices.Sorted(maps.Keys(targetTree))
		for _, rel := range strings.Split(listing, "\x00") {
			if rel != "" && !target.has(rel) {
				absent = append(absent, rel)
			}
		}
		restored.Oversize = append(restored.Oversize, huge.matching(".")...)
	}
	// as returns the display path reported by a safe restore for a checked-out path.
	as := func(rel string) string { return cmp.Or(planned[rel], rel) }
	// Track paths where restoring would overwrite or delete unsaved files (kept during safe restores, blocking full restores).
	var blocked []string
	hold := func(rel, at string) {
		switch {
		case restored.Safe:
			restored.Edits = append(restored.Edits, rel)
		case !slices.Contains(blocked, at):
			blocked = append(blocked, at)
		}
	}
	// Collect extra files eligible for deletion: only files and symlinks saved in the safety snapshot under real directories.
	gone := names(folding)
	for _, rel := range absent {
		path := filepath.Join(wd, filepath.FromSlash(rel))
		info, err := os.Lstat(path)
		switch {
		case err != nil || !fileLike(path, info) && info.Mode()&os.ModeSymlink == 0:
		// Keep paths that were excluded when the target checkpoint was taken regardless of their current size.
		case unheld.has(filepath.ToSlash(rel)):
			restored.Oversize = append(restored.Oversize, rel)
		case !plainParents(wd, path):
			restored.Linked = append(restored.Linked, rel)
		// Check oversize before saved so a file that grew past the limit after an earlier snapshot is never deleted unsaved.
		case s.oversize(path):
			restored.Oversize = append(restored.Oversize, rel)
		case saved.has(filepath.ToSlash(rel)):
			gone.add(rel)
		default:
			hold(rel, rel)
		}
	}
	// Paths git may replace during checkout: full restores can replace anything in the safety snapshot, while safe restores only replace
	// paths already scheduled for removal so preserved user edits stay untouched.
	spared := saved
	if restored.Safe {
		spared = gone
	}
	// Cache parent directory classification so each ancestor is inspected once.
	folders := map[string]spot{}
	var write []string
	for _, rel := range checkout {
		switch kind, at := s.spotAt(wd, filepath.ToSlash(rel), saved, spared, folders); kind {
		case spotLarge:
			restored.Oversize = append(restored.Oversize, as(rel))
		case spotHeld:
			hold(as(rel), at)
		// Skip junctions and mount points because git treats them as directories and would write outside the project.
		case spotLinked:
			restored.Linked = append(restored.Linked, as(rel))
		default:
			write = append(write, rel)
		}
	}
	if len(blocked) > 0 {
		s.unsave(wd, index, name, before, safety)
		return nil, obstructed(blocked, wd)
	}
	if file != "" && len(checkout) == 0 && gone.empty() && len(restored.FailedDeletes) == 0 && len(restored.Oversize) == 0 &&
		len(restored.Linked) == 0 {
		s.unsave(wd, index, name, before, safety)
		return nil, errors.New("Checkpoint does not contain " + file + ".")
	}
	for _, rel := range absent {
		if !gone.has(rel) {
			continue
		}
		path := filepath.Join(wd, filepath.FromSlash(rel))
		// Re-verify parent directories right before removal in case a parent was swapped for a symlink.
		if !plainParents(wd, path) {
			restored.Linked = append(restored.Linked, rel)
			continue
		}
		if err := folder.Remove(filepath.FromSlash(rel)); err != nil {
			log.Warn().Err(err).Msg("Restore could not remove " + rel)
			restored.FailedDeletes = append(restored.FailedDeletes, rel)
			continue
		}
		restored.Deleted = append(restored.Deleted, rel)
		pruneEmptyParents(folder, wd, filepath.Dir(path))
	}
	ok, errs = true, ""
	// Saves the safety snapshot index, with its time, so rolling back a failed checkout only rewrites files that actually changed, and
	// rewrites every one of them (putBack).
	staged, stagedErr := git.ReadIndex(index)
	if len(write) > 0 {
		if ok, errs, err = s.checkoutSelected(wd, sha, index, write); err != nil {
			ok, errs = false, err.Error()
		}
	}
	if !ok {
		// Roll back deleted and partially checked-out files to the safety snapshot before returning the error.
		s.unlockIndex(project)
		var kept *git.Index
		if stagedErr == nil {
			kept = &staged
		}
		left := s.putBack(wd, folder, index, kept, safety, saved, gone, write)
		s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", "-m", cmp.Or(s.tip(wd, name), sha))
		reason := "Could not restore files: " + strs.Full(cmp.Or(errs, "Git did not return an error message."))
		if len(left) == 0 {
			s.unsave(wd, index, name, before, safety)
			return nil, errors.New(reason + " Your files were restored to their previous state.")
		}
		return nil, errors.New(putBackFailed(reason, left, safety, file))
	}
	// If nothing was written or deleted, roll back the safety snapshot and skip notifying other sessions.
	if len(write) == 0 && len(restored.Deleted) == 0 {
		s.unsave(wd, index, name, before, safety)
		return restored, nil
	}
	// Resets the project index to the latest ref tip (or target tree) to clear stale staged entries after checkout.
	s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", "-m", cmp.Or(s.tip(wd, name), sha))
	if restored.Safe {
		left := slices.Concat(restored.Oversize, restored.FailedDeletes, restored.Linked, restored.Edits)
		for _, rel := range plan {
			if !slices.Contains(left, rel) {
				restored.Files = append(restored.Files, rel)
			}
		}
	}
	s.trim(wd, name)
	// Pruning replays kept snapshots as new commits, so report the current tip hash for the safety snapshot.
	restored.Safety = short(cmp.Or(s.tip(wd, name), safety))
	// Record the restore so other sessions in this directory are notified on their next turn.
	s.noteRestore(Restore{Folder: wd, To: restored.To, File: file, Files: restored.Files, Deleted: restored.Deleted,
		Linked: restored.Linked, At: time.Now()})
	return restored, nil
}

// putBackFailed formats an error when a failed checkout could not roll back every modified file, naming the affected paths and the
// rollback command to recover from the safety checkpoint (always using --all or the explicit path rather than a safe restore, because
// partially written files will not match the agent write ledger).
func putBackFailed(reason string, left []string, safety, file string) string {
	command := "/rollback " + short(safety) + " --all"
	if file != "" {
		command = "/rollback " + short(safety) + " " + filepath.ToSlash(file)
	}
	return fmt.Sprintf("%s Restoring %s back to their previous state also failed, so they may have changed. Checkpoint %s saved their "+
		"state before this restore. Run %s to restore it.", reason, strs.AndMore(left, 6), short(safety), command)
}

// why returns the commit subject for sha, or "" if git cannot read it.
func (s *Store) why(wd, sha string) string {
	if ok, reason, _ := s.git(wd, step{}, "log", "--format=%s", "-1", sha); ok {
		return reason
	}
	return ""
}

// plan partitions changed files since sha into agent-written files to restore and user-edited files to keep.
// Returns known=false when no agent writes are recorded so a full restore runs instead. Oversize files are placed in restore regardless
// of author so Restore skips and reports them as oversize.
func (s *Store) plan(wd, sha string) (restore, kept []string, known bool, err error) {
	ledger := s.ledger(hash(s.Project(wd)))
	if len(ledger) == 0 {
		return nil, nil, false, nil
	}
	// Stage into an isolated index and object directory without modifying the main store or project index.
	folder, at, err := s.apart()
	if err == nil {
		defer removeTree(folder)
		err = s.copyIndex(context.Background(), wd, at.index)
	}
	if err != nil {
		return nil, nil, false, fmt.Errorf("Could not determine which files changed since checkpoint %s (%s), so nothing was restored. "+
			"Check that %s is writable.", short(sha), strs.Line(err.Error()), s.base)
	}
	// Unreadable files stay at their indexed versions while everything else stages. Any other error must fail so we do not misclassify changes.
	ok, _, errs := s.add(context.Background(), wd, at, fenced(linked(context.Background(), wd)))
	names := ""
	if ok {
		ok, names, errs = s.git(wd, at, "diff", "--name-only", "-z", sha, "--cached")
	}
	if !ok {
		log.Warn().Str("directory", wd).Str("reason", errs).Msg("Safe restore could not determine which files changed")
		return nil, nil, false, fmt.Errorf("Could not determine which files changed since checkpoint %s, so nothing was restored. Check that "+
			"every file in %s is readable and %s is writable.", short(sha), wd, s.base)
	}
	restore, kept = []string{}, []string{}
	for _, rel := range strings.Split(names, "\x00") {
		if rel == "" {
			continue
		}
		path := filepath.Join(wd, rel)
		if s.oversize(path) {
			restore = append(restore, rel)
			continue
		}
		written, noted := ledger[path]
		current, _ := fsx.Digest(path)
		if noted && (current == "" || current == written.SHA256) {
			restore = append(restore, rel)
		} else {
			kept = append(kept, rel)
		}
	}
	return restore, kept, true, nil
}

// treeFiles extracts non-gitlink file paths from ls-tree -r -z output.
func treeFiles(listing string) map[string]bool {
	files := map[string]bool{}
	for _, record := range strings.Split(listing, "\x00") {
		if record == "" || strings.HasPrefix(record, "160000 commit ") {
			continue
		}
		if _, path, ok := strings.Cut(record, "\t"); ok && path != "" {
			files[path] = true
		}
	}
	return files
}

// within normalizes file relative to wd as a slash-separated path so "./src/" and "../project/src" both become "src".
func within(wd, file string) string {
	if rel, err := filepath.Rel(wd, filepath.Join(wd, file)); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return filepath.ToSlash(filepath.Clean(file))
}

// unrestorable formats the error when a restore targets nested git repositories excluded from checkpoints.
func unrestorable(nested []string, file string) string {
	repos, them := "the nested git repository "+nested[0], "it"
	if len(nested) > 1 {
		repos, them = "the nested git repositories "+strs.And(nested), "them"
	}
	advice := "Restore a file or folder outside " + them
	if file == "" {
		advice = "Restore files or folders outside " + them + " individually"
	}
	return "Nothing was restored because the checkpoint does not include files inside " + repos + ". " + advice + ", and use git inside " +
		them + " to revert changes there."
}

// paths stores slash-separated relative paths for lookup, optionally folding case and Unicode normalization on case-folding filesystems.
type paths struct {
	folds bool
	// Maps normalized lookup keys to their original listed path.
	listed map[string]string
}

// names returns an empty path set, enabling case and Unicode folding when folds is true.
func names(folds bool) paths { return paths{folds: folds, listed: map[string]string{}} }

// key normalizes rel for lookup, applying case-folded NFC when folds is true.
func (p paths) key(rel string) string {
	if p.folds {
		return fsx.FoldAll(rel)
	}
	return rel
}

func (p paths) add(rel string) { p.listed[p.key(rel)] = rel }

func (p paths) has(rel string) bool {
	_, ok := p.listed[p.key(rel)]
	return ok
}

// name returns the original spelling stored in the set for rel.
func (p paths) name(rel string) (string, bool) {
	listed, ok := p.listed[p.key(rel)]
	return listed, ok
}

func (p paths) empty() bool { return len(p.listed) == 0 }

// matching returns sorted paths equal to or beneath rel, or all paths when rel is ".".
func (p paths) matching(rel string) []string {
	want := p.key(rel)
	var out []string
	for key, path := range p.listed {
		if rel == "." || key == want || strings.HasPrefix(key, want+"/") {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// around returns sorted paths equal to, beneath, or above rel, or all paths when rel is ".".
func (p paths) around(rel string) []string {
	want := p.key(rel)
	var out []string
	for key, path := range p.listed {
		if rel == "." || key == want || strings.HasPrefix(key, want+"/") || strings.HasPrefix(want, key+"/") {
			out = append(out, path)
		}
	}
	slices.Sort(out)
	return out
}

// folds reports whether wd's filesystem is case-insensitive by probing the first entry with letters (skipping excluded folders and links)
// to see if its case-swapped path resolves to the same file. Returns false when no entry contains letters.
func folds(wd string) bool {
	for queue := []string{wd}; len(queue) > 0; queue = queue[1:] {
		entries, _ := os.ReadDir(queue[0])
		for _, entry := range entries {
			named := entry.Name()
			swapped := strings.Map(func(r rune) rune {
				if unicode.IsUpper(r) {
					return unicode.ToLower(r)
				}
				return unicode.ToUpper(r)
			}, named)
			if swapped != named {
				info, err := os.Lstat(filepath.Join(queue[0], named))
				other, otherErr := os.Lstat(filepath.Join(queue[0], swapped))
				return err == nil && otherErr == nil && os.SameFile(info, other)
			}
			// Do not traverse symlinks or junctions because their target may live on another filesystem.
			if entry.IsDir() && !excludedFolder(named) {
				queue = append(queue, filepath.Join(queue[0], named))
			}
		}
	}
	return false
}

// unsave reverts a safety snapshot taken by a restore that made no changes, restoring ref name and the project index to before (or
// deleting ref name if the project did not have a prior snapshot) so checkpoint numbers stay unchanged. Orphaned objects are left for gc.
func (s *Store) unsave(wd, index, name, before, safety string) {
	if safety == "" || safety == before {
		return
	}
	if before == "" {
		if ok, _, _ := s.git(wd, step{}, "update-ref", "-d", name, safety); ok {
			s.markPending()
		}
		return
	}
	if ok, _, _ := s.git(wd, step{}, "update-ref", name, before, safety); ok {
		s.markPending()
		s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", "-m", before)
	}
}

// obstructed returns an error refusing a restore that would delete or overwrite unsaved files in blocked.
func obstructed(blocked []string, wd string) error {
	return fmt.Errorf("Nothing was restored because it would delete or overwrite %s, which are not saved in any checkpoint. Move those "+
		"files out of %s and try again.", strs.AndMore(blocked, 6), wd)
}

// putBack rolls back files modified before a failed checkout to the safety snapshot and returns any paths that could not be reverted.
// It first puts back kept, the index saved before the checkout, when that could be read: git writes the index of a checkout that failed
// with the checkpoint's version of each file it could not write and no record of that file on disk, so checking out from safety on that
// index writes such a file again though it holds what safety holds, and fails again where the first checkout failed. Put back with its
// time (git.Index), the saved index has the checkout from safety rewrite only the files that changed since, and every one of them; when
// it cannot be put back, the index the checkout left stays, which rewrites more files but misses none. Deletes files the checkout may
// have created where nothing existed before, then checks out all deleted, overwritten, or parent-conflicting paths from safety.
func (s *Store) putBack(wd string, folder *os.Root, index string, kept *git.Index, safety string, saved, gone paths, write []string) []string {
	if kept != nil {
		if err := kept.CopyTo(index); err != nil {
			log.Warn().Err(err).Msg("Failed restore could not reset checkpoint index")
		}
	}
	written := names(saved.folds)
	above := names(saved.folds)
	var left []string
	for _, rel := range write {
		written.add(rel)
		for at := strings.LastIndex(rel, "/"); at > 0; at = strings.LastIndex(rel[:at], "/") {
			above.add(rel[:at])
		}
		if saved.has(rel) {
			continue
		}
		path := filepath.Join(wd, filepath.FromSlash(rel))
		info, err := os.Lstat(path)
		if err != nil || !fileLike(path, info) && info.Mode()&os.ModeSymlink == 0 {
			continue
		}
		if !plainParents(wd, path) || folder.Remove(filepath.FromSlash(rel)) != nil {
			left = append(left, rel)
			continue
		}
		pruneEmptyParents(folder, wd, filepath.Dir(path))
	}
	var back []string
	for _, rel := range saved.listed {
		inside := false
		for at := strings.LastIndex(rel, "/"); at > 0 && !inside; at = strings.LastIndex(rel[:at], "/") {
			inside = written.has(rel[:at])
		}
		if gone.has(rel) || written.has(rel) || above.has(rel) || inside {
			back = append(back, rel)
		}
	}
	slices.Sort(back)
	if len(back) == 0 {
		return left
	}
	ok, errs, err := s.checkoutSelected(wd, safety, index, back)
	if ok && err == nil {
		return left
	}
	// git writes every file it can before exiting non-zero, so diff against safety to find which paths failed to roll back.
	still, err := s.differing(wd, safety, back, saved.folds)
	if err != nil {
		log.Warn().Err(err).Str("reason", errs).Msg("Failed restore could not determine which files were rolled back")
		return append(left, back...)
	}
	for _, rel := range still {
		log.Warn().Str("path", rel).Str("reason", errs).Msg("Failed restore could not roll back file")
	}
	return append(left, still...)
}

// differing returns the subset of paths in wd that differ from safety, using case folding when folding is true.
// Reads safety into a temporary index and runs a single git diff against the working tree.
func (s *Store) differing(wd, safety string, paths []string, folding bool) ([]string, error) {
	scratch, err := os.MkdirTemp(s.store(), "restore-differing-")
	if err != nil {
		return nil, err
	}
	defer removeTree(scratch)
	at := step{index: filepath.Join(scratch, "index")}
	if ok, _, errs := s.git(wd, at, "read-tree", safety); !ok {
		return nil, errors.New("Could not read checkpoint " + short(safety) + ". " + strs.Full(cmp.Or(errs, "Git did not return an error message.")))
	}
	ok, listed, errs := s.git(wd, at, "diff", "--name-only", "--no-renames", "-z")
	if !ok {
		return nil, errors.New("Could not compare files with checkpoint " + short(safety) + ". " + strs.Full(cmp.Or(errs, "Git did not return an error message.")))
	}
	wanted := names(folding)
	for _, rel := range paths {
		wanted.add(rel)
	}
	var out []string
	for _, rel := range strings.Split(listed, "\x00") {
		if named, held := wanted.name(rel); rel != "" && held {
			out = append(out, named)
		}
	}
	slices.Sort(out)
	return out, nil
}

// plain reports whether path is a real directory (not a file, symlink, junction, or mount point).
func plain(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && folderInfo(info)
}

// folderInfo reports whether info (from os.Lstat) represents a real directory. Go preserves ModeDir on non-name-surrogate Windows
// reparse points (such as cloud-sync folders that git treats as normal directories) while clearing it on symlinks, junctions, and mounts.
func folderInfo(info fs.FileInfo) bool { return info.IsDir() }

// fileLike reports whether info at path (from os.Lstat) describes a file git saves content for: a regular file,
// or on Windows a cloud-sync placeholder file (ModeIrregular that is neither a junction nor a directory).
func fileLike(path string, info fs.FileInfo) bool {
	switch info.Mode().Type() {
	case 0:
		return true
	case fs.ModeIrregular:
		_, _, isJoint := fsx.Joint(path)
		return !isJoint && !fsx.IsDir(path)
	}
	return false
}

// large returns slash-separated paths under wd exceeding the per-file size limit. After taking a snapshot, any untracked non-excluded
// file in index is oversize (since junctions and the checkpoint store are already excluded).
func (s *Store) large(wd, index string) ([]string, error) {
	if s.fileMB <= 0 {
		return nil, nil
	}
	args := append([]string{"ls-files", "-z", "--others", "--exclude-standard", "--"}, s.left(wd, fenced(linked(context.Background(), wd)))...)
	ok, listed, errs := s.git(wd, step{index: index}, args...)
	if !ok {
		return nil, errors.New(strs.Full(cmp.Or(errs, "Git did not return an error message.")))
	}
	var out []string
	for _, rel := range strings.Split(listed, "\x00") {
		if rel != "" && s.oversize(filepath.Join(wd, filepath.FromSlash(rel))) {
			out = append(out, rel)
		}
	}
	return out, nil
}

// plainParents reports whether root and every ancestor directory of target under root are real directories rather than symlinks or junctions.
func plainParents(root, target string) bool {
	rel, err := filepath.Rel(root, filepath.Dir(target))
	if err != nil || !filepath.IsLocal(rel) || !plain(root) {
		return false
	}
	if rel == "." {
		return true
	}
	cur := root
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		if cur = filepath.Join(cur, name); !plain(cur) {
			return false
		}
	}
	return true
}

// pruneEmptyParents removes empty directories from dir up toward root through folder, stopping at any non-empty or non-real directory.
func pruneEmptyParents(folder *os.Root, root, dir string) {
	root = filepath.Clean(root)
	for cur := filepath.Clean(dir); cur != root && fsx.Below(cur, root); cur = filepath.Dir(cur) {
		rel, err := filepath.Rel(root, cur)
		if err != nil || !plainParents(root, cur) || !plain(cur) || folder.Remove(rel) != nil {
			return
		}
	}
}

// spot classifies what currently exists at or above a path targeted by checkout.
type spot int

const (
	// Empty path, or only saved files already safe to replace.
	spotFree spot = iota
	// Real directory where git can safely write child files.
	spotFolder
	// Oversize file excluded from the safety snapshot.
	spotLarge
	// Unsaved file or directory that must not be overwritten.
	spotHeld
	// Junction or mount point that git would traverse outside the project.
	spotLinked
)

// junction reports whether info at path is a Windows junction or mount point (live or broken).
func junction(path string, info fs.FileInfo) bool {
	if info.Mode().Type() != fs.ModeIrregular {
		return false
	}
	_, _, ok := fsx.Joint(path)
	return ok || fsx.IsDir(path)
}

// spotAt checks whether checking out rel would overwrite an unsaved file, oversize file, or junction, returning the obstruction kind and
// path. Because git checkout forces replacements (unlinking files blocking directories, deleting directories blocking files, and following
// junctions), files at rel must be in saved and replaced ancestors or children must be in spared. Results for ancestor folders are cached.
func (s *Store) spotAt(wd, rel string, saved, spared paths, folders map[string]spot) (spot, string) {
	components := strings.Split(rel, "/")
	for i := 1; i < len(components); i++ {
		above := strings.Join(components[:i], "/")
		kind, seen := folders[spared.key(above)]
		if !seen {
			at := filepath.Join(wd, filepath.FromSlash(above))
			info, err := os.Lstat(at)
			switch {
			case err != nil:
				kind = spotFree
			// Check real directory before spared because git indexes nested repo directories by name.
			case folderInfo(info):
				kind = spotFolder
			// Check junction before spared because git always traverses junctions when writing.
			case junction(at, info):
				kind = spotLinked
			case spared.has(above):
				kind = spotFree
			default:
				kind = spotHeld
			}
			folders[spared.key(above)] = kind
		}
		switch kind {
		case spotFree:
			return spotFree, ""
		case spotHeld, spotLinked:
			return kind, above
		}
	}
	path := filepath.Join(wd, filepath.FromSlash(rel))
	info, err := os.Lstat(path)
	switch {
	case err != nil:
		return spotFree, ""
	case folderInfo(info):
		if holds(path, rel, spared) {
			return spotHeld, rel
		}
		return spotFree, ""
	case junction(path, info):
		return spotLinked, rel
	// Check oversize before saved so a file that grew past the limit after an earlier snapshot is never overwritten unsaved.
	case s.oversize(path):
		return spotLarge, rel
	case saved.has(rel):
		return spotFree, ""
	}
	return spotHeld, rel
}

// holds reports whether the directory at path contains any unreadable entry or any non-directory entry absent from spared.
func holds(path, rel string, spared paths) bool {
	found := false
	filepath.WalkDir(path, func(at string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			return nil
		}
		inner, rerr := filepath.Rel(path, at)
		if err != nil || rerr != nil || !spared.has(rel+"/"+filepath.ToSlash(inner)) {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// gitlinks extracts nested git repository paths (mode 160000) from ls-tree -r -z output.
func gitlinks(listing string) []string {
	var paths []string
	for _, record := range strings.Split(listing, "\x00") {
		if !strings.HasPrefix(record, "160000 commit ") {
			continue
		}
		if _, path, ok := strings.Cut(record, "\t"); ok {
			paths = append(paths, path)
		}
	}
	return paths
}

// uncaptured returns the suffix appended to a snapshot reason when nested git repositories were skipped.
func uncaptured(nested []string) string {
	if len(nested) == 1 {
		return ", excluding nested git repository " + nested[0]
	}
	return ", excluding nested git repositories " + strs.And(nested)
}

// checkoutSelected checks out selected paths using a NUL-delimited literal pathspec file.
func (s *Store) checkoutSelected(wd, sha, index string, selected []string) (bool, string, error) {
	scratch, err := os.MkdirTemp(s.store(), "restore-select-")
	if err != nil {
		return false, "", err
	}
	defer removeTree(scratch)
	spec := filepath.Join(scratch, "pathspec")
	if err := os.WriteFile(spec, []byte(strings.Join(selected, "\x00")+"\x00"), 0o600); err != nil {
		return false, "", err
	}
	ok, _, errs := s.git(wd, step{timeout: s.timeout * 2, index: index, env: map[string]string{"GIT_LITERAL_PATHSPECS": "1"}},
		"checkout", sha, "--pathspec-from-file="+spec, "--pathspec-file-nul")
	return ok, errs, nil
}

// spanBase returns the tree hash of the newest snapshot at or before since, or the oldest kept if all are newer.
func (s *Store) spanBase(wd string, since time.Time) string {
	ok, out, _ := s.git(wd, step{allowed: []int{128, 129}}, "log", ref(hash(wd)), "--format=%T|%at", "-n", strconv.Itoa(s.snapshots))
	if !ok {
		return ""
	}
	type row struct {
		tree string
		at   int64
	}
	var rows []row
	for _, line := range strings.Split(out, "\n") {
		tree, stamp, _ := strings.Cut(line, "|")
		at, err := strconv.ParseInt(stamp, 10, 64)
		if tree != "" && err == nil {
			rows = append(rows, row{tree, at})
		}
	}
	start := float64(since.UnixNano()) / 1e9
	if !slices.ContainsFunc(rows, func(r row) bool { return float64(r.at) >= math.Floor(start) }) {
		return ""
	}
	for _, r := range rows {
		if float64(r.at) <= start {
			return r.tree
		}
	}
	return rows[len(rows)-1].tree
}

// Changed returns sorted paths modified, added, or deleted since the snapshot covering since.
func (s *Store) Changed(dir string, since time.Time) []string {
	if !s.enabled || since.IsZero() {
		return nil
	}
	wd := fsx.Written(dir)
	if !s.made() {
		return nil
	}
	release, err := lock(context.Background(), s.base)
	if err != nil {
		return nil
	}
	defer release()
	tree := s.spanBase(wd, since)
	if tree == "" {
		return nil
	}
	return s.changedFrom(wd, Baseline{Tree: tree})
}

// changedFrom returns sorted working-tree paths that differ from baseline, reading a mark's tree from its folder.
func (s *Store) changedFrom(wd string, baseline Baseline) []string {
	// Validates the git object hash so corrupt records cannot pass invalid arguments to git.
	if !objectName().MatchString(baseline.Tree) {
		return nil
	}
	scratch, err := os.MkdirTemp(s.store(), "undo-hint-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(scratch)
	index := step{index: filepath.Join(scratch, "index"), env: s.objectsIn(s.folder(baseline))}
	// Merge into a copy of the project index, which keeps its time (git.Index), to preserve cached file stats so git only hashes modified
	// files, and every one of them.
	ok := false
	if kept, err := git.ReadIndex(s.index(hash(wd))); err == nil && kept.CopyTo(index.index) == nil {
		ok, _, _ = s.git(wd, step{index: index.index, env: index.env, allowed: []int{128}}, "read-tree", "-m", baseline.Tree)
	}
	if !ok {
		if ok, _, _ = s.git(wd, index, "read-tree", baseline.Tree); !ok {
			return nil
		}
	}
	// Files below a junction or mount point are never in a baseline, and git would read them as new.
	outside := append([]string{"--"}, s.left(wd, fenced(linked(context.Background(), wd)))...)
	okChanged, changed, _ := s.git(wd, index, append([]string{"diff", "--name-only", "-z"}, outside...)...)
	okNew, added, _ := s.git(wd, index, append([]string{"ls-files", "--others", "--exclude-standard", "-z"}, outside...)...)
	if !okChanged || !okNew {
		return nil
	}
	seen := map[string]bool{}
	var paths []string
	for _, path := range strings.Split(changed+"\x00"+added, "\x00") {
		if path != "" && !seen[path] {
			seen[path] = true
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}
