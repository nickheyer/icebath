package checkpoints

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/rs/zerolog/log"

	checkpointsconfig "github.com/lotekrelay/icebath/v2/internal/checkpoints/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Take snapshots workdir and returns the commit hash, or the existing tip if nothing changed.
// Skips the filesystem root, the home directory, directories exceeding maxFiles entries, and empty directories.
// Respects ctx while waiting for the store lock and before staging begins, then finishes staging once started to keep the project index
// consistent. Failures are logged and return "".
func (s *Store) Take(ctx context.Context, workdir, reason string) string {
	if !s.enabled {
		return ""
	}
	wd := fsx.Written(workdir)
	if wd == filepath.Dir(wd) || wd == home() {
		log.Debug().Str("directory", wd).Msg("Checkpoint skipped: directory too broad")
		return ""
	}
	release, err := lock(ctx, s.base)
	if err != nil {
		log.Debug().Err(err).Msg("Checkpoint failed (non-fatal)")
		return ""
	}
	defer release()
	sha, skipped, err := s.take(ctx, wd, reason, false)
	if err != nil {
		log.Debug().Err(err).Msg("Checkpoint failed (non-fatal)")
		return ""
	}
	if skipped != "" {
		log.Debug().Str("directory", wd).Str("reason", skipped).Msg("Checkpoint skipped")
	}
	return sha
}

// take snapshots wd under the store lock and returns the new commit hash, or the tip when nothing changed.
// When skipped is non-empty it explains why no snapshot was saved. When safety is true (used before a restore), it snapshots even an
// empty directory so the restore can be undone and leaves pruning to the restore. Aborts if ctx is canceled before staging starts.
func (s *Store) take(ctx context.Context, wd, reason string, safety bool) (sha, skipped string, err error) {
	failure, err := s.init()
	if err != nil {
		return "", "", err
	}
	if failure != "" {
		return "", "The checkpoint store could not be set up. " + strs.Full(failure), nil
	}
	s.touch(wd)
	entries, junctions := count(ctx, wd)
	if ctx.Err() != nil {
		return "", "The operation was canceled before the checkpoint finished.", nil
	}
	if entries > maxFiles {
		return "", fmt.Sprintf("The folder contains more than %s files and subdirectories outside excluded folders like node_modules. "+
			"Move unnecessary files out of the project and try again.", strs.Thousands(maxFiles)), nil
	}
	project := hash(wd)
	index, name := s.index(project), ref(project)
	s.unlockIndex(project)
	if fsx.Exists(index) {
		if tip := s.tip(wd, name); tip != "" {
			// A single-tree merge keeps the file stats cached for every entry the tip shares, so staging reads only changed files.
			s.git(wd, step{index: index, allowed: []int{128}}, "read-tree", "-m", tip)
		} else {
			os.Remove(index)
		}
	} else if err := os.MkdirAll(filepath.Dir(index), 0o700); err != nil {
		return "", "", err
	}
	if ctx.Err() != nil {
		return "", "The operation was canceled before the checkpoint finished.", nil
	}
	left, ok, errs := s.stage(context.Background(), wd, step{index: index}, junctions, true)
	if !ok {
		log.Warn().Str("directory", wd).Str("reason", errs).Msg("Checkpoint skipped: git could not stage the files")
		return "", "Git could not read the project's files. Check that you can read every file in " + wd + ".", nil
	}
	tip := s.tip(wd, name)
	if tip != "" {
		// Reuses the tip only when both the tree and the excluded-file list match, since changes to oversize or unreadable files affect
		// what a later restore must preserve.
		same, _, _ := s.git(wd, step{index: index, allowed: []int{1}}, "diff-index", "--cached", "--quiet", tip)
		if same && slices.Equal(s.unheld(wd, tip), left) {
			log.Debug().Msg("Checkpoint skipped: no changes in " + wd)
			return tip, "", nil
		}
	} else if !safety && len(left) == 0 {
		if ok, listed, _ := s.git(wd, step{index: index}, "ls-files", "--cached"); ok && strings.TrimSpace(listed) == "" {
			log.Debug().Msg("Checkpoint skipped: empty tree in " + wd)
			return "", "", nil
		}
	}
	unsaved := func(what, errs string) string {
		log.Warn().Str("directory", wd).Str("reason", errs).Msg("Checkpoint skipped: git could not " + what)
		return "Git could not save the checkpoint. Check that " + s.base + " is writable and has free disk space."
	}
	ok, tree, errs := s.git(wd, step{index: index}, "write-tree")
	if !ok || tree == "" {
		return "", unsaved("write the file tree", errs), nil
	}
	reason = strs.Line(reason)
	if ok, listing, _ := s.git(wd, step{}, "ls-tree", "-r", "-z", tree); ok {
		if nested := gitlinks(listing); len(nested) > 0 {
			log.Info().Str("directory", wd).Str("repositories", strings.Join(nested, ", ")).
				Msg("Checkpoint does not capture nested git repositories")
			reason += uncaptured(nested)
		}
	}
	args := []string{"commit-tree", tree, "--no-gpg-sign", "-F", "-"}
	if tip != "" {
		args = append(args, "-p", tip)
	}
	ok, sha, errs = s.git(wd, step{index: index, input: []byte(message(reason, left))}, args...)
	if !ok || sha == "" {
		return "", unsaved("write the checkpoint", errs), nil
	}
	update := []string{"update-ref", name, sha}
	if tip != "" {
		update = append(update, tip)
	}
	if ok, _, errs := s.git(wd, step{}, update...); !ok {
		return "", unsaved("record the checkpoint", errs), nil
	}
	log.Debug().Str("directory", wd).Str("reason", reason).Str("hash", short(sha)).Msg("Checkpoint taken")
	if !safety {
		// Pruning replays kept snapshots as new commits, so return the post-prune tip hash.
		s.trim(wd, name)
		if tip := s.tip(wd, name); tip != "" {
			sha = tip
		}
	}
	return sha, "", nil
}

// leftOut prefixes lines in a snapshot's commit body listing excluded paths as ASCII Go-quoted strings so arbitrary byte sequences
// round-trip cleanly.
const leftOut = "Left-out: "

// message formats a snapshot commit message with reason on the subject line and any excluded paths in a second paragraph.
func message(reason string, left []string) string {
	var b strings.Builder
	reason = strs.Line(reason)
	if reason == "" && len(left) > 0 {
		// Ensure git always sees a non-empty subject line separate from the excluded-path trailer lines.
		reason = "Checkpoint"
	}
	b.WriteString(reason)
	b.WriteString("\n")
	for i, rel := range left {
		if i == 0 {
			b.WriteString("\n")
		}
		b.WriteString(leftOut + strconv.QuoteToASCII(rel) + "\n")
	}
	return b.String()
}

// unheld returns the sorted slash-separated paths excluded from sha when it was taken (oversize or unreadable).
// Restoring to sha leaves those paths untouched because those files already existed when the snapshot was taken.
func (s *Store) unheld(wd, sha string) []string {
	ok, body, _ := s.git(wd, step{allowed: []int{128}}, "log", "-1", "--format=%b", sha)
	if !ok {
		return nil
	}
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if quoted, found := strings.CutPrefix(strings.TrimSpace(line), leftOut); found {
			if rel, err := strconv.Unquote(quoted); err == nil && rel != "" {
				out = append(out, rel)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// stage adds the working tree under wd into at.index while excluding the checkpoint store, junctions/mount points, oversize files, and
// unreadable files. Skipping oversize files avoids hashing large files on every snapshot. When drop is true, already staged files
// that exceed the size limit are also unstaged (snapshots require this, while marks can omit it because RecordSince ignores oversize
// files). Returns the sorted list of excluded paths, whether git staged the remaining files, and git's stderr on failure.
func (s *Store) stage(ctx context.Context, wd string, at step, junctions []string, drop bool) (left []string, ok bool, errs string) {
	specs := fenced(junctions)
	if s.fileMB > 0 {
		// Check only files git add would hash: untracked files and tracked files with modified metadata.
		for _, rel := range s.unstaged(ctx, wd, at, specs) {
			if s.oversize(filepath.Join(wd, filepath.FromSlash(rel))) {
				left = append(left, rel)
				specs = append(specs, ":(exclude,literal)"+rel)
			}
		}
	}
	ok, unread, errs := s.add(ctx, wd, at, specs)
	if !ok {
		return nil, false, errs
	}
	if unread {
		// Unstage files that failed to open so stale index entries from earlier snapshots are not mistaken for current content on restore.
		var locked []string
		for _, rel := range s.unstaged(ctx, wd, at, specs) {
			if unreadable(filepath.Join(wd, filepath.FromSlash(rel))) {
				locked = append(locked, rel)
			}
		}
		log.Warn().Str("directory", wd).Strs("files", locked).Str("reason", errs).
			Msg("Git could not read some files, excluding them from checkpoints")
		s.unstage(ctx, wd, at.index, locked)
		left = append(left, locked...)
	}
	if drop {
		left = append(left, s.dropOversize(ctx, wd, at.index)...)
	}
	slices.Sort(left)
	return slices.Compact(left), true, ""
}

// unstaged returns slash-separated paths under wd that git add would read into at.index (untracked or modified files outside specs),
// or nil if the git listing fails.
func (s *Store) unstaged(ctx context.Context, wd string, at step, specs []string) []string {
	listing := append([]string{"ls-files", "-z", "--others", "--modified", "--exclude-standard", "--"}, s.left(wd, specs)...)
	ok, listed, _ := s.run(ctx, wd, step{index: at.index, env: at.env}, listing...)
	if !ok {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, rel := range strings.Split(listed, "\x00") {
		if rel != "" && !seen[rel] {
			seen[rel] = true
			out = append(out, rel)
		}
	}
	return out
}

// unreadable reports whether path is a regular file that cannot be opened for reading. Symlinks always return false because git stores
// the link target directly.
func unreadable(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !fileLike(path, info) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return true
	}
	f.Close()
	return false
}

// add runs git add -A under wd into at.index while excluding the checkpoint store and specs via a NUL-delimited pathspec file.
// Unreadable files cause git to stage everything else and exit with 1, which add reports with ok=true and unread=true.
func (s *Store) add(ctx context.Context, wd string, at step, specs []string) (ok, unread bool, errs string) {
	specs = s.left(wd, specs)
	args := []string{"add", "-A", "--ignore-errors"}
	if len(specs) > 0 {
		scratch, err := os.MkdirTemp(s.store(), "stage-")
		if err != nil {
			return false, false, err.Error()
		}
		defer removeTree(scratch)
		spec := filepath.Join(scratch, "pathspec")
		if err := os.WriteFile(spec, []byte(strings.Join(specs, "\x00")+"\x00"), 0o600); err != nil {
			return false, false, err.Error()
		}
		args = append(args, "--pathspec-from-file="+spec, "--pathspec-file-nul")
	}
	code, _, errs := s.exit(ctx, wd, step{timeout: s.timeout * 2, index: at.index, env: at.env, allowed: []int{1}}, args...)
	return code == 0 || code == 1, code == 1, errs
}

// left prepends pathspec exclusions for the checkpoint store and its lock when they reside inside wd.
func (s *Store) left(wd string, specs []string) []string {
	if outside := s.outside(wd); len(outside) > 1 {
		return append(slices.Clone(outside[1:]), specs...)
	}
	return specs
}

// short returns the first 8 characters of sha.
func short(sha string) string { return sha[:min(8, len(sha))] }

// oversize reports whether path exceeds the per-file size limit. Symlinks return false because git stores the link target rather than
// the target file's bytes.
func (s *Store) oversize(path string) bool {
	if s.fileMB <= 0 {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && fileLike(path, info) && info.Size() > int64(s.fileMB)*1024*1024
}

// dropOversize unstages cached files in index that exceed the per-file size limit, stopping if ctx is canceled, and returns their paths.
func (s *Store) dropOversize(ctx context.Context, wd, index string) []string {
	if s.fileMB <= 0 {
		return nil
	}
	ok, listed, _ := s.run(ctx, wd, step{index: index}, "ls-files", "--cached", "-z")
	if !ok || listed == "" {
		return nil
	}
	var large []string
	for _, rel := range strings.Split(listed, "\x00") {
		if rel != "" && s.oversize(filepath.Join(wd, filepath.FromSlash(rel))) {
			large = append(large, rel)
		}
	}
	if len(large) == 0 {
		return nil
	}
	log.Debug().Msgf("Checkpoint: dropping %s (>%s) from index", strs.Count(len(large), "oversize file"),
		s.told(checkpointsconfig.MaxFileSize, fmt.Sprintf("%d MB", s.fileMB)))
	s.unstage(ctx, wd, index, large)
	return large
}

// unstage removes rels from index in batches of 200 without modifying working tree files, stopping if ctx is canceled.
// Uses --force because the bare store has no HEAD (so git treats modified files as having unstaged changes) and literal pathspecs so
// glob characters match only exact filenames.
func (s *Store) unstage(ctx context.Context, wd, index string, rels []string) {
	literal := step{index: index, allowed: []int{128}, env: map[string]string{"GIT_LITERAL_PATHSPECS": "1"}}
	for chunk := range slices.Chunk(rels, 200) {
		s.run(ctx, wd, literal, append([]string{"rm", "--cached", "--force", "--ignore-unmatch", "--quiet", "--"}, chunk...)...)
	}
}

// key returns a comparison key for path, folded to lowercase on Windows.
func key(path string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(filepath.Clean(path))
	}
	return filepath.Clean(path)
}

// Project resolves the root directory for path using tracked projects, project markers below home, or path's directory.
func (s *Store) Project(path string) string {
	if owner, ok := s.Holding(path); ok {
		return owner
	}
	path = fsx.Written(path)
	candidate := path
	if !fsx.IsDir(path) {
		candidate = filepath.Dir(path)
	}
	broad := map[string]bool{}
	if dir := home(); dir != "" {
		for p := fsx.Resolved(dir); ; p = filepath.Dir(p) {
			broad[key(p)] = true
			if filepath.Dir(p) == p {
				break
			}
		}
	}
	for check := candidate; check != filepath.Dir(check) && !broad[key(check)]; check = filepath.Dir(check) {
		for _, marker := range markers {
			if fsx.Exists(filepath.Join(check, marker)) {
				return check
			}
		}
	}
	return candidate
}

// Holding returns the deepest tracked project root containing path, or ("", false) if none matches.
func (s *Store) Holding(path string) (string, bool) {
	path = fsx.Written(path)
	candidate := path
	if !fsx.IsDir(path) {
		candidate = filepath.Dir(path)
	}
	owner, depth := "", -1
	for _, meta := range s.projects() {
		if meta.Workdir == "" {
			continue
		}
		root := filepath.Clean(meta.Workdir)
		if !fsx.Within(candidate, root) {
			continue
		}
		if parts := len(strings.Split(root, string(filepath.Separator))); parts > depth {
			owner, depth = root, parts
		}
	}
	return owner, owner != ""
}

// Record saves the SHA-256 digest of an agent-written file ("" if deleted) for safe restores. Failures are logged.
func (s *Store) Record(path string) {
	if !s.enabled {
		return
	}
	path = fsx.Written(path)
	sum, _ := fsx.Digest(path)
	if sum == "" && fsx.Exists(path) {
		return
	}
	release, err := lock(context.Background(), s.base)
	if err != nil {
		log.Debug().Str("path", path).Err(err).Msg("Recording an agent write failed")
		return
	}
	defer release()
	project := hash(s.Project(path))
	ledger := s.ledger(project)
	ledger[path] = write{SHA256: sum, TS: now()}
	s.keep(project, ledger)
}

// RecordSince marks every path changed since baseline as agent-written so safe restores can revert command side effects, then discards
// the mark. Concurrent writes while the command ran are attributed to it, and every restore takes a safety snapshot first so overwritten
// files remain recoverable. Oversize files are skipped because baselines omit them and restores never modify them.
func (s *Store) RecordSince(workdir string, baseline Baseline) {
	if !s.enabled || baseline.Tree == "" {
		s.Discard(baseline)
		return
	}
	wd := fsx.Written(workdir)
	release, err := lock(context.Background(), s.base)
	if err != nil {
		log.Debug().Str("directory", wd).Err(err).Msg("Recording a command's changes failed")
		s.Discard(baseline)
		return
	}
	defer release()
	s.recordSince(wd, baseline)
}

// recordSince is RecordSince for a caller that holds the store lock.
func (s *Store) recordSince(wd string, baseline Baseline) {
	defer s.Discard(baseline)
	ledgers := map[string]map[string]write{}
	for _, rel := range s.changedFrom(wd, baseline) {
		path := filepath.Join(wd, filepath.FromSlash(rel))
		if s.oversize(path) {
			continue
		}
		sum, _ := fsx.Digest(path)
		if sum == "" && fsx.Exists(path) {
			continue
		}
		project := hash(s.Project(path))
		if ledgers[project] == nil {
			ledgers[project] = s.ledger(project)
		}
		ledgers[project][path] = write{SHA256: sum, TS: now()}
	}
	for project, ledger := range ledgers {
		s.keep(project, ledger)
	}
}

// Refusal explains why local checkpoints cannot cover backend, or returns "" if supported.
func Refusal(backend terminal.Backend) string {
	switch {
	case backend.Container:
		return "Checkpoints are disabled when commands run in " + backend.Title + " because those files live in its sandbox, not on this machine."
	case backend.Remote:
		return "Checkpoints are disabled when commands run on " + backend.Title + " because those files live on another machine."
	}
	return ""
}
