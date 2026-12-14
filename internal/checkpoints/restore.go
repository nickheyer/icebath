package checkpoints

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	shortstatFiles      = regexp.MustCompile(`(\d+) file`)
	shortstatInsertions = regexp.MustCompile(`(\d+) insertion`)
	shortstatDeletions  = regexp.MustCompile(`(\d+) deletion`)
	commitHash          = regexp.MustCompile(`\A[0-9a-fA-F]{4,64}\n?\z`)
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
	}{{shortstatFiles, &entry.Files}, {shortstatInsertions, &entry.Insertions}, {shortstatDeletions, &entry.Deletions}} {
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

// Resolve resolves a 1-based snapshot index or returns reference as-is if non-numeric.
func (s *Store) Resolve(ctx context.Context, dir, reference string) (string, error) {
	if _, ok := numbered(reference); !ok {
		return reference, nil
	}
	return Pick(s.Snapshots(ctx, dir), reference)
}

// Pick resolves a 1-based snapshot index from hashes or returns reference as-is if non-numeric.
func Pick(hashes []string, reference string) (string, error) {
	number, ok := numbered(reference)
	if !ok {
		return reference, nil
	}
	if number < 1 || number > len(hashes) {
		return "", fmt.Errorf("There is no checkpoint with that number. Use a number from 1 to %s.", strs.Number(float64(len(hashes))))
	}
	return hashes[number-1], nil
}

// numbered parses a 1-based snapshot index with optional underscores, returning false if non-numeric.
func numbered(reference string) (int, bool) {
	number, err := strconv.Atoi(strings.ReplaceAll(strings.TrimSpace(reference), "_", ""))
	return number, err == nil
}

// checkHash validates a checkpoint commit hash.
func checkHash(sha string) error {
	switch {
	case strings.TrimSpace(sha) == "":
		return errors.New("No checkpoint was specified.")
	case strings.HasPrefix(sha, "-"):
		return fmt.Errorf("%q is not a valid checkpoint ID (cannot start with -).", sha)
	case !commitHash.MatchString(sha):
		return fmt.Errorf("%q is not a valid checkpoint. Use its number, or 4 to 64 hex characters from its ID.", sha)
	}
	return nil
}

// checkFile validates that file is a literal relative path within wd.
func checkFile(file, wd string) error {
	trimmed := strings.TrimSpace(file)
	switch {
	case trimmed == "":
		return errors.New("No file was specified.")
	case strings.HasPrefix(file, "-") || strings.HasPrefix(trimmed, "-"):
		return fmt.Errorf("%q is not a valid file path (cannot start with -).", file)
	case strings.HasPrefix(file, ":") || strings.HasPrefix(trimmed, ":"):
		return fmt.Errorf("%q is not a valid file path (cannot start with :).", file)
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
	release, err := lock(s.base)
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
	ok, _, _ := s.run(ctx, wd, step{}, "cat-file", "-t", sha)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("Checkpoint %s not found.", sha)
	}
	project := hash(wd)
	index := s.index(project)
	s.git(wd, step{timeout: s.timeout * 2, index: index}, append([]string{"add", "-A"}, s.outside(wd)...)...)
	okStat, stat, _ := s.run(ctx, wd, step{index: index}, "diff", "--stat", sha, "--cached")
	okPatch, patch, _ := s.run(ctx, wd, step{index: index}, "diff", sha, "--cached", "--no-color")
	s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", ref(project))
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
	// Paths restored, user edits preserved, oversize files skipped, and failed deletions.
	Files         []string
	Edits         []string
	Oversize      []string
	FailedDeletes []string
}

// Restore reverts the project or a single file to sha after taking a safety snapshot.
// When safe is true, user-edited files are preserved.
func (s *Store) Restore(dir, sha, file string, safe bool) (*Restored, error) {
	release, err := lock(s.base)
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
	if ok, _, _ := s.git(wd, step{}, "cat-file", "-t", sha); !ok {
		return nil, fmt.Errorf("Checkpoint %s not found.", sha)
	}
	ok, tree, errs := s.git(wd, step{}, "ls-tree", "-r", "-z", sha)
	if !ok {
		return nil, errors.New("Could not read checkpoint: " + errs)
	}
	targetTree := treeFiles(tree)
	nested := gitlinks(tree)
	var selected []string
	narrowed := false
	if len(nested) > 0 {
		blocked, picked, err := s.selection(wd, sha, file, nested)
		if err != nil {
			return nil, err
		}
		if len(blocked) > 0 {
			return nil, fmt.Errorf("Restore aborted because the checkpoint does not include nested git repositories: %s.",
				strings.Join(blocked, ", "))
		}
		selected, narrowed = picked, picked != nil
	}
	restored := &Restored{To: short(sha), Directory: wd, File: file}
	var plan []string
	if safe && file == "" {
		restore, kept, known, err := s.plan(wd, sha)
		if err != nil {
			return nil, err
		}
		if known {
			restored.Safe, restored.Edits, plan = true, kept, restore
			if len(plan) == 0 {
				restored.Reason = "nothing to restore (all changed files were user-edited)"
				return restored, nil
			}
		}
	}
	if _, err := s.take(wd, "before restoring "+short(sha), false); err != nil {
		return nil, err
	}
	project := hash(wd)
	index := s.index(project)
	slow := step{timeout: s.timeout * 2, index: index, env: map[string]string{"GIT_LITERAL_PATHSPECS": "1"}}
	switch {
	case restored.Safe:
		var checkout []string
		for _, rel := range plan {
			slashed := filepath.ToSlash(rel)
			switch {
			case targetTree[slashed] || targetTree[rel]:
				checkout = append(checkout, rel)
			case s.oversize(filepath.Join(wd, filepath.FromSlash(rel))):
				restored.Oversize = append(restored.Oversize, rel)
			default:
				target := filepath.Join(wd, filepath.FromSlash(rel))
				info, err := os.Lstat(target)
				if err != nil || !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
					continue
				}
				if err := os.Remove(target); err != nil {
					log.Warn().Err(err).Msg("Safe restore: could not remove " + rel)
					restored.FailedDeletes = append(restored.FailedDeletes, rel)
				} else {
					pruneEmptyParents(wd, filepath.Dir(target))
				}
			}
		}
		ok, errs = true, ""
		if len(checkout) > 0 {
			if ok, errs, err = s.checkoutSelected(wd, sha, index, checkout); err != nil {
				return nil, err
			}
		}
	case narrowed:
		if ok, errs, err = s.checkoutSelected(wd, sha, index, selected); err != nil {
			return nil, err
		}
	case file != "":
		ok, _, errs = s.git(wd, slow, "checkout", sha, "--", file)
		if !ok {
			// If file was created after sha, remove it when restoring a single file.
			slashed := filepath.ToSlash(filepath.Clean(file))
			if !targetTree[slashed] {
				target := filepath.Join(wd, filepath.FromSlash(slashed))
				if info, lerr := os.Lstat(target); lerr == nil && (info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0) {
					if rerr := os.Remove(target); rerr != nil {
						restored.FailedDeletes = append(restored.FailedDeletes, slashed)
					} else {
						pruneEmptyParents(wd, filepath.Dir(target))
					}
					ok, errs = true, ""
				}
			}
		}
	default:
		_, currentListing, _ := s.git(wd, step{index: index}, "ls-files", "-z")
		ok, errs = true, ""
		if len(targetTree) > 0 {
			if ok, errs, err = s.checkoutSelected(wd, sha, index, slices.Sorted(maps.Keys(targetTree))); err != nil {
				return nil, err
			}
		}
		if ok {
			for _, rel := range strings.Split(currentListing, "\x00") {
				if rel == "" || targetTree[rel] || targetTree[filepath.ToSlash(rel)] || insideGitlinks(rel, nested) {
					continue
				}
				target := filepath.Join(wd, filepath.FromSlash(rel))
				info, lerr := os.Lstat(target)
				if lerr != nil || !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0 {
					continue
				}
				if rerr := os.Remove(target); rerr != nil {
					log.Warn().Err(rerr).Msg("Restore: could not remove " + rel)
					restored.FailedDeletes = append(restored.FailedDeletes, rel)
				} else {
					pruneEmptyParents(wd, filepath.Dir(target))
				}
			}
		}
	}
	// Reset the project index to the latest ref tip (or target tree) so checkout leaves no stale staged entries.
	s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", cmp.Or(s.tip(wd, ref(project)), sha))
	if !ok {
		return nil, errors.New("Could not restore files: " + errs)
	}
	restored.Reason = "unknown"
	if ok, reason, _ := s.git(wd, step{}, "log", "--format=%s", "-1", sha); ok {
		restored.Reason = reason
	}
	if restored.Safe {
		for _, rel := range plan {
			if !slices.Contains(restored.Oversize, rel) && !slices.Contains(restored.FailedDeletes, rel) {
				restored.Files = append(restored.Files, rel)
			}
		}
	}
	s.trim(wd, ref(hash(wd)))
	// Record the restore so other sessions in this directory are notified on their next turn.
	s.noteRestore(Restore{Folder: wd, To: restored.To, File: file, Files: restored.Files, At: time.Now()})
	return restored, nil
}

// plan partitions changed files since sha into agent-written files to restore and user-edited files to keep.
// Returns known=false when no agent writes are recorded so a full restore runs instead.
func (s *Store) plan(wd, sha string) (restore, kept []string, known bool, err error) {
	project := hash(wd)
	index := s.index(project)
	s.git(wd, step{timeout: s.timeout * 2, index: index}, append([]string{"add", "-A"}, s.outside(wd)...)...)
	ok, names, errs := s.git(wd, step{index: index}, "diff", "--name-only", "-z", sha, "--cached")
	s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", ref(project))
	if !ok {
		return nil, nil, false, errors.New("Could not determine changed files: " + errs)
	}
	ledger := s.ledger(hash(s.Project(wd)))
	if len(ledger) == 0 {
		return nil, nil, false, nil
	}
	restore, kept = []string{}, []string{}
	for _, rel := range strings.Split(names, "\x00") {
		if rel == "" {
			continue
		}
		path := filepath.Join(wd, rel)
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

// insideGitlinks reports whether rel overlaps any nested gitlink repository path.
func insideGitlinks(rel string, nested []string) bool {
	if len(nested) == 0 {
		return false
	}
	relParts := parts(filepath.ToSlash(rel))
	for _, repo := range nested {
		if overlap(relParts, parts(filepath.ToSlash(repo))) {
			return true
		}
	}
	return false
}

// pruneEmptyParents removes empty directories between dir and root after restore deletions.
func pruneEmptyParents(root, dir string) {
	root = filepath.Clean(root)
	for cur := filepath.Clean(dir); cur != root && fsx.Below(cur, root); cur = filepath.Dir(cur) {
		if os.Remove(cur) != nil {
			return
		}
	}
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

// uncaptured returns the note that ends a snapshot's reason when the snapshot could not capture the nested repositories' files.
func uncaptured(nested []string) string {
	return ", without the nested git repositories " + strs.And(nested)
}

// parts splits a relative path into non-empty components, omitting "." segments.
func parts(path string) []string {
	separators := "/"
	if runtime.GOOS == "windows" {
		separators = `/\`
	}
	var out []string
	for _, part := range strings.FieldsFunc(path, func(r rune) bool { return strings.ContainsRune(separators, r) }) {
		if part != "." {
			out = append(out, part)
		}
	}
	return out
}

// overlap reports whether one path component slice is a prefix of the other.
func overlap(a, b []string) bool {
	n := min(len(a), len(b))
	return slices.Equal(a[:n], b[:n])
}

// selection checks whether restoring file or the project would affect nested gitlinks and expands file pathspecs via a scratch index.
func (s *Store) selection(wd, sha, file string, nested []string) (blocked, selected []string, err error) {
	if file == "" {
		return nested, nil, nil
	}
	requested := parts(file)
	if rel, err := filepath.Rel(wd, filepath.Clean(filepath.Join(wd, file))); err == nil && filepath.IsLocal(rel) {
		requested = parts(rel)
	}
	for _, repo := range nested {
		if overlap(requested, parts(filepath.ToSlash(repo))) {
			blocked = append(blocked, repo)
		}
	}
	if len(blocked) > 0 {
		return blocked, nil, nil
	}
	scratch, err := os.MkdirTemp(s.store(), "restore-inspect-")
	if err != nil {
		return nil, nil, err
	}
	defer removeTree(scratch)
	inspect := step{index: filepath.Join(scratch, "index"), env: map[string]string{"GIT_LITERAL_PATHSPECS": "1"}}
	ok, _, errs := s.git(wd, inspect, "read-tree", sha)
	listed := ""
	if ok {
		ok, listed, errs = s.git(wd, inspect, "ls-files", "--stage", "--error-unmatch", "-z", "--", file)
	}
	if !ok {
		return nil, nil, errors.New("Could not inspect files to restore: " + errs)
	}
	selected = []string{}
	for _, record := range strings.Split(listed, "\x00") {
		_, path, ok := strings.Cut(record, "\t")
		if !ok {
			continue
		}
		if strings.HasPrefix(record, "160000 ") {
			blocked = append(blocked, path)
		}
		selected = append(selected, path)
	}
	if len(selected) == 0 && len(blocked) == 0 {
		return nil, nil, errors.New("Checkpoint does not contain " + file + ".")
	}
	return blocked, selected, nil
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
	release, err := lock(s.base)
	if err != nil {
		return nil
	}
	defer release()
	tree := s.spanBase(wd, since)
	if tree == "" {
		return nil
	}
	return s.changedFrom(wd, tree)
}

// changedFrom returns sorted working-tree paths that differ from tree.
func (s *Store) changedFrom(wd, tree string) []string {
	scratch, err := os.MkdirTemp(s.store(), "undo-hint-")
	if err != nil {
		return nil
	}
	defer os.RemoveAll(scratch)
	index := step{index: filepath.Join(scratch, "index")}
	if ok, _, _ := s.git(wd, index, "read-tree", tree); !ok {
		return nil
	}
	outside := s.outside(wd)
	okChanged, changed, _ := s.git(wd, index, append([]string{"diff", "--name-only", "-z"}, outside...)...)
	okNew, added, _ := s.git(wd, index, append([]string{"ls-files", "--others", "--exclude-standard", "-z"}, outside...)...)
	if !okChanged || !okNew {
		return nil
	}
	var paths []string
	for _, path := range strings.Split(changed+"\x00"+added, "\x00") {
		if path != "" && !slices.Contains(paths, path) {
			paths = append(paths, path)
		}
	}
	slices.Sort(paths)
	return paths
}
