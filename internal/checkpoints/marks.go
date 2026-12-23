package checkpoints

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Baseline identifies a tree used to measure command file changes: either an isolated mark beside the store (storing only objects
// missing from the store until changes are recorded) or a snapshot tree in the store. Snapshot trees are only safe for immediate
// comparisons because pruning can drop them while a command runs.
type Baseline struct {
	// Tree or commit hash used as the comparison baseline (empty if unavailable).
	Tree string `json:"tree"`
	// Mark directory name under marksDir (empty when backed by a snapshot).
	Mark string `json:"mark,omitempty"`
}

// marks returns the directory containing isolated marks and temporary staging trees.
func (s *Store) marks() string { return filepath.Join(s.base, marksDir) }

// folder returns the mark directory path for b, or "" for snapshots or invalid relative names.
func (s *Store) folder(b Baseline) string {
	if b.Mark == "" || b.Mark == "." || b.Mark != filepath.Base(b.Mark) || !filepath.IsLocal(b.Mark) {
		return ""
	}
	return filepath.Join(s.marks(), b.Mark)
}

// objectName validates a full hex git object hash so untrusted values (such as flag-like strings) never reach git.
var objectName = lazyRegexp(`\A[0-9a-f]{40,64}\z`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// treeFile stores a mark's root tree hash once written so garbage collection pins referenced store objects.
const treeFile = "tree"

// apart creates an isolated directory under marksDir for staging trees without writing objects into the main store (used for marks,
// diffs, and safe-restore comparisons). Directory names start with a nanosecond timestamp. Returns the directory path and a git step
// configured with a local index and alternate object directory pointing to the main store.
func (s *Store) apart() (string, step, error) {
	if err := os.MkdirAll(s.marks(), 0o700); err != nil {
		return "", step{}, err
	}
	folder, err := os.MkdirTemp(s.marks(), strconv.FormatInt(time.Now().UnixNano(), 10)+"-")
	if err != nil {
		return "", step{}, err
	}
	if err := os.Mkdir(filepath.Join(folder, "objects"), 0o700); err != nil {
		removeTree(folder)
		return "", step{}, err
	}
	return folder, step{index: filepath.Join(folder, "index"), env: s.objectsIn(folder)}, nil
}

// objectsIn returns git environment variables writing new objects into folder/objects while reading existing objects from the store,
// or nil when folder is empty.
func (s *Store) objectsIn(folder string) map[string]string {
	if folder == "" {
		return nil
	}
	return map[string]string{"GIT_OBJECT_DIRECTORY": filepath.Join(folder, "objects"),
		"GIT_ALTERNATE_OBJECT_DIRECTORIES": alternate(filepath.Join(s.store(), "objects"))}
}

// alternate formats path as a single GIT_ALTERNATE_OBJECT_DIRECTORIES entry, C-quoting paths containing the list separator or a leading
// double quote so git parses them verbatim.
func alternate(path string) string {
	if !strings.ContainsRune(path, filepath.ListSeparator) && !strings.HasPrefix(path, `"`) {
		return path
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(path) + `"`
}

// copyIndex copies the project's git index to index, with its time (git.Index), and merges the latest snapshot into it so staging only
// re-reads modified files. Without the time, a mark would hold what a file rewritten to the same size in the second the index recorded
// it held before, and a list of changed files would leave it out. Merging drops entries unreachable from the latest snapshot (such as
// leftovers from restores or failed snapshots) that garbage collection could delete before write-tree runs. If the project has no index
// or snapshot, its index cannot be read or copied, or merging fails, index starts empty, and staging reads every file: slower, as right.
func (s *Store) copyIndex(ctx context.Context, wd, index string) error {
	project := hash(wd)
	kept, err := git.ReadIndex(s.index(project))
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Debug().Err(err).Str("directory", wd).Msg("Could not read the project's checkpoint index; reading every file")
		}
		return ctx.Err()
	}
	ok, tip, _ := s.run(ctx, wd, step{allowed: []int{128}}, "rev-parse", "--verify", ref(project)+"^{commit}")
	if !ok || tip == "" {
		return ctx.Err()
	}
	// A copy that cannot be made leaves nothing at index (git.Index), so the merge below starts from an empty index.
	if err := kept.CopyTo(index); err != nil {
		log.Debug().Err(err).Str("directory", wd).Msg("Could not copy the project's checkpoint index; reading every file")
	}
	if ok, _, _ := s.run(ctx, wd, step{index: index, allowed: []int{128}}, "read-tree", "-m", tip); !ok {
		// Remove both the partial index and any lock file left if git was interrupted mid-write.
		for _, left := range []string{index, index + ".lock"} {
			if err := os.Remove(left); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return ctx.Err()
}

// Mark stages dir into an isolated mark directory and returns a Baseline for RecordSince to compare command changes against.
// New objects stay inside the mark directory instead of the main store, and RecordSince or Discard deletes the mark once finished.
// Returns an empty Baseline when checkpoints are disabled, dir is too broad or exceeds maxFiles, ctx is canceled, or git fails.
// Initial store setup runs to completion so the store is never left half-initialized.
func (s *Store) Mark(ctx context.Context, dir string) Baseline {
	if !s.enabled {
		return Baseline{}
	}
	wd := fsx.Written(dir)
	if wd == filepath.Dir(wd) || wd == home() {
		return Baseline{}
	}
	release, err := lock(ctx, s.base)
	if err != nil {
		log.Debug().Err(err).Str("directory", wd).Msg("Failed to mark files before command")
		return Baseline{}
	}
	defer release()
	if ctx.Err() != nil {
		return Baseline{}
	}
	if failure, err := s.init(); err != nil || failure != "" {
		log.Debug().Err(err).Str("directory", wd).Str("reason", failure).Msg("Failed to mark files before command")
		return Baseline{}
	}
	entries, junctions := count(ctx, wd)
	if ctx.Err() != nil {
		return Baseline{}
	}
	if entries > maxFiles {
		log.Debug().Msgf("Marking files skipped: >%d files in %s", maxFiles, wd)
		return Baseline{}
	}
	folder, at, err := s.apart()
	if err != nil {
		log.Debug().Err(err).Msg("Failed to mark files before command")
		return Baseline{}
	}
	kept := false
	defer func() {
		// Drops the temporary index once write-tree finishes.
		os.Remove(at.index)
		if !kept {
			removeTree(folder)
		}
	}()
	if err := s.copyIndex(ctx, wd, at.index); err != nil {
		log.Debug().Err(err).Msg("Failed to mark files before command")
		return Baseline{}
	}
	if _, ok, errs := s.stage(ctx, wd, at, junctions, false); !ok {
		log.Debug().Str("directory", wd).Msg("Failed to mark files before command: " + errs)
		return Baseline{}
	}
	ok, tree, errs := s.run(ctx, wd, at, "write-tree")
	if !ok || !objectName().MatchString(tree) || ctx.Err() != nil {
		log.Debug().Str("directory", wd).Msg("Failed to mark files before command: " + errs)
		return Baseline{}
	}
	// Saves the root tree hash so garbage collection pins referenced objects in the store even if snapshots are pruned.
	if err := fsx.Write(filepath.Join(folder, treeFile), []byte(tree+"\n"), 0o600); err != nil {
		log.Debug().Err(err).Str("directory", wd).Msg("Failed to mark files before command")
		return Baseline{}
	}
	kept = true
	return Baseline{Tree: tree, Mark: filepath.Base(folder)}
}

// Discard removes the mark directory for baseline once it is no longer needed. Snapshot baselines are ignored.
func (s *Store) Discard(baseline Baseline) {
	folder := s.folder(baseline)
	if folder == "" {
		return
	}
	if err := removeTree(folder); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Debug().Err(err).Str("mark", folder).Msg("Could not remove pre-command file mark")
	}
}

// sweepMarks deletes mark directories older than markAge that are not referenced by any active background command record,
// cleaning up marks left behind by crashed processes under the store lock.
func (s *Store) sweepMarks() {
	entries, err := os.ReadDir(s.marks())
	if err != nil {
		return
	}
	named := map[string]bool{}
	for _, h := range s.records() {
		named[h.Baseline.Mark] = true
	}
	for _, entry := range entries {
		if named[entry.Name()] || time.Since(markedAt(entry)) <= markAge {
			continue
		}
		if err := removeTree(filepath.Join(s.marks(), entry.Name())); err != nil {
			log.Debug().Err(err).Str("mark", entry.Name()).Msg("Could not remove pre-command file mark")
		}
	}
}

// markedAt parses a mark directory's creation timestamp from its leading nanosecond prefix, falling back to its modification time.
func markedAt(entry fs.DirEntry) time.Time {
	stamp, _, _ := strings.Cut(entry.Name(), "-")
	if nanos, err := strconv.ParseInt(stamp, 10, 64); err == nil {
		return time.Unix(0, nanos)
	}
	if info, err := entry.Info(); err == nil {
		return info.ModTime()
	}
	return time.Now()
}

// markRefs is the temporary ref namespace used to pin mark-referenced store objects during garbage collection.
const markRefs = "refs/marks"

// pin creates temporary refs under markRefs under the store lock so git gc keeps every store object referenced by active marks.
// Because a mark directory only stores objects absent from the main store at mark time, its tree can reference trees and blobs in the
// main store that would otherwise become unreachable after pruning. Passing mark directories directly to gc as alternates would cause
// gc to omit objects present in the marks from its new pack, so pin builds a synthetic tree in the main store instead. Unreadable marks
// are skipped, while operational errors abort gc. unpin removes these temporary refs afterward.
func (s *Store) pin() error {
	s.unpin()
	entries, err := os.ReadDir(s.marks())
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	pinned := 0
	objectPattern := objectName()
	for _, entry := range entries {
		folder := filepath.Join(s.marks(), entry.Name())
		data, err := os.ReadFile(filepath.Join(folder, treeFile))
		tree := strings.TrimSpace(string(data))
		if err != nil || !objectPattern.MatchString(tree) {
			continue
		}
		needed, err := s.needed(folder, tree)
		if err != nil {
			return err
		}
		if len(needed) == 0 {
			continue
		}
		var listing strings.Builder
		for i, object := range needed {
			listing.WriteString(object + "\t" + strconv.Itoa(i) + "\n")
		}
		list, err := s.must(step{input: []byte(listing.String())}, "mktree")
		if err != nil {
			return err
		}
		if _, err := s.must(step{}, "update-ref", markRefs+"/"+strconv.Itoa(pinned), list); err != nil {
			return err
		}
		pinned++
	}
	return nil
}

// needed returns git mktree entries for every store object referenced by the mark tree in folder.
// When the store already contains a subtree, its children are omitted because pinning the subtree keeps everything beneath it reachable.
// Returns nil if git exits with 1 (indicating a missing or corrupt tree), and returns an error on other git failures such as timeouts.
func (s *Store) needed(folder, tree string) ([]string, error) {
	unreadable := func(reason string) ([]string, error) {
		log.Warn().Str("mark", folder).Str("reason", reason).Msg("Mark tree is unreadable, skipping for garbage collection")
		return nil, nil
	}
	reading := step{env: s.objectsIn(folder), allowed: []int{1}}
	code, _, errs := s.exit(context.Background(), s.base, reading, "cat-file", "-e", tree)
	listed := ""
	if code == 0 {
		code, listed, errs = s.exit(context.Background(), s.base, reading, "ls-tree", "-r", "-t", "-z", tree)
	}
	if code == 1 {
		return unreadable(errs)
	}
	if code != 0 {
		return nil, fmt.Errorf("git could not read checkpoint mark: %s", errs)
	}
	// Tree entry metadata (root tree comes first with an empty path).
	type object struct{ path, kind, name string }
	objects := []object{{"", "tree", tree}}
	objectPattern := objectName()
	for _, record := range strings.Split(listed, "\x00") {
		head, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(head)
		// Skip gitlink entries (commits belonging to nested repositories, not stored here).
		if !ok || len(fields) != 3 || fields[1] != "tree" && fields[1] != "blob" || !objectPattern.MatchString(fields[2]) {
			continue
		}
		objects = append(objects, object{path, fields[1], fields[2]})
	}
	var asked strings.Builder
	for _, o := range objects {
		asked.WriteString(o.name + "\n")
	}
	// Query only the main store so mark-local objects report as missing.
	answered, err := s.must(step{input: []byte(asked.String())}, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	answers := strings.Split(answered, "\n")
	if len(answers) != len(objects) {
		return nil, fmt.Errorf("`git cat-file` returned %d of %d checkpoint objects", len(answers), len(objects))
	}
	// Track which subtrees exist in the main store so their descendants are not redundantly listed.
	held := map[string]bool{}
	var out []string
	for i, o := range objects {
		// git cat-file --batch-check outputs "<hash> <type> <size>" for present objects or "<hash> missing".
		answer := strings.Fields(answers[i])
		here := len(answer) == 3
		if here && answer[1] != o.kind {
			// Guard against a corrupt mark treeFile pointing to a non-tree object in the store.
			return unreadable("the store has " + o.name + " as a " + answer[1] + ", not a " + o.kind)
		}
		if o.kind == "tree" {
			held[o.path] = here
		}
		parent := ""
		if at := strings.LastIndex(o.path, "/"); at >= 0 {
			parent = o.path[:at]
		}
		if !here || o.path != "" && held[parent] {
			continue
		}
		mode := "100644 blob "
		if o.kind == "tree" {
			mode = "040000 tree "
		}
		out = append(out, mode+o.name)
	}
	return out, nil
}

// unpin deletes all temporary refs under markRefs under the store lock.
func (s *Store) unpin() {
	ok, out, _ := s.git(s.base, step{allowed: []int{128}}, "for-each-ref", "--format=%(refname)", markRefs)
	if !ok {
		return
	}
	for _, name := range git.Lines(out) {
		s.git(s.base, step{allowed: []int{128}}, "update-ref", "-d", name)
	}
}
