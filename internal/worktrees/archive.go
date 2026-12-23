package worktrees

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// ArchivePrefix is the ref namespace for archived worktrees.
const ArchivePrefix = "refs/icebath/archive/"

// Subject prefix for archive commit messages.
const archiveSubject = "icebath worktree archive: "

// Git author and committer identity for archive commits.
var archiveIdentity = sync.OnceValue(func() map[string]string {
	return map[string]string{
		"GIT_AUTHOR_NAME": "icebath worktree archive", "GIT_AUTHOR_EMAIL": "icebath-archive@localhost",
		"GIT_COMMITTER_NAME": "icebath worktree archive", "GIT_COMMITTER_EMAIL": "icebath-archive@localhost",
	}
})

// Git config settings to preserve exact file bytes on disk.
var rawContent = [][2]string{{"core.autocrlf", "false"}, {"core.safecrlf", "false"}, {"core.eol", "lf"}}

// ArchiveError indicates a snapshot or restore failure, requiring the worktree to be kept.
type ArchiveError struct{ Message string }

func (e *ArchiveError) Error() string { return e.Message }

// Skipped records an untracked file excluded from an archive for exceeding the size limit.
type Skipped struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// ArchiveMeta stores worktree metadata embedded in an archive commit message.
type ArchiveMeta struct {
	Version  int    `json:"version"`
	Name     string `json:"name"`
	Path     string `json:"path"`
	RepoRoot string `json:"repo_root"`
	// Checked-out branch, or empty if detached
	Branch      string    `json:"branch"`
	Head        string    `json:"head"`
	IndexCommit string    `json:"index_commit"`
	Created     int64     `json:"created"`
	Reason      string    `json:"reason"`
	Skipped     []Skipped `json:"skipped_untracked"`
}

// Archive represents a snapshotted worktree ref and its metadata.
type Archive struct {
	Ref     string
	Name    string
	Sha     string
	Created time.Time
	Meta    ArchiveMeta
	// SHA-256 digest of staged index entries at snapshot time
	Staged string
}

// archiveEnv returns a hardened git environment for archive operations, optionally targeting a temporary index file.
func archiveEnv(ctx context.Context, dir, index string) (map[string]string, error) {
	env := repoEnv(ctx, dir)
	if env == nil {
		return nil, &ArchiveError{FilterDiscoveryFailed}
	}
	for key, value := range archiveIdentity() {
		env[key] = value
	}
	git.Configure(env, rawContent...)
	if index != "" {
		env["GIT_INDEX_FILE"] = index
	}
	return env, nil
}

// lockless returns a copy of env with GIT_OPTIONAL_LOCKS=0 for read-only git commands.
func lockless(env map[string]string) map[string]string {
	out := make(map[string]string, len(env)+1)
	for key, value := range env {
		out[key] = value
	}
	out["GIT_OPTIONAL_LOCKS"] = "0"
	return out
}

// archiveRun executes a git command for archiving with a 5-minute default timeout.
func archiveRun(ctx context.Context, dir string, env map[string]string, timeout time.Duration, input []byte,
	args ...string) (*git.Result, error) {
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	return git.Run(ctx, dir, env, timeout, input, args...)
}

// tail returns trimmed stderr from a git invocation.
func tail(stderr string) string {
	return strings.TrimSpace(stderr)
}

// archiveOK runs git and returns stdout, or an ArchiveError on non-zero exit.
func archiveOK(ctx context.Context, dir string, env map[string]string, timeout time.Duration, input []byte, args ...string) (string, error) {
	result, err := archiveRun(ctx, dir, env, timeout, input, args...)
	if err != nil {
		return "", err
	}
	if result.Code != 0 {
		return "", &ArchiveError{fmt.Sprintf("`git %s` failed: %s", args[0], tail(result.Stderr))}
	}
	return result.Stdout, nil
}

// rawAttrs runs git with --attr-source set to an empty tree to bypass filters and CRLF conversion, falling back for git < 2.40.
func rawAttrs(ctx context.Context, dir string, env map[string]string, empty string, args ...string) (string, error) {
	result, err := archiveRun(ctx, dir, env, 0, nil, append([]string{"--attr-source", empty}, args...)...)
	if err != nil {
		return "", err
	}
	if result.Code != 0 && strings.Contains(result.Stderr, "attr-source") {
		if result, err = archiveRun(ctx, dir, env, 0, nil, args...); err != nil {
			return "", err
		}
	}
	if result.Code != 0 {
		return "", &ArchiveError{fmt.Sprintf("`git %s` failed: %s", args[0], tail(result.Stderr))}
	}
	return result.Stdout, nil
}

// Regular file entry from the git index.
type indexEntry struct{ mode, sha, path string }

// regularEntries lists all regular file entries in the configured git index.
func regularEntries(ctx context.Context, dir string, env map[string]string) ([]indexEntry, error) {
	out, err := archiveOK(ctx, dir, env, 0, nil, "ls-files", "-s", "-z")
	if err != nil {
		return nil, err
	}
	var entries []indexEntry
	for _, record := range strings.Split(out, "\x00") {
		meta, path, _ := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if path != "" && len(fields) == 3 && (fields[0] == "100644" || fields[0] == "100755") {
			entries = append(entries, indexEntry{fields[0], fields[1], path})
		}
	}
	return entries, nil
}

// rehashRaw re-hashes regular files in the temporary index directly from disk without filters.
func rehashRaw(ctx context.Context, tree string, env map[string]string) error {
	all, err := regularEntries(ctx, tree, env)
	if err != nil {
		return err
	}
	var entries []indexEntry
	for _, entry := range all {
		if info, err := os.Lstat(filepath.Join(tree, entry.path)); err == nil && info.Mode().IsRegular() {
			entries = append(entries, entry)
		}
	}
	if len(entries) == 0 {
		return nil
	}
	var batch []string
	for _, entry := range entries {
		if !strings.Contains(entry.path, "\n") && !strings.HasPrefix(entry.path, `"`) {
			batch = append(batch, entry.path)
		}
	}
	shas := map[string]string{}
	if len(batch) > 0 {
		out, err := archiveOK(ctx, tree, env, 0, []byte(strings.Join(batch, "\n")+"\n"), "hash-object", "-w", "--no-filters", "--stdin-paths")
		if err != nil {
			return err
		}
		for i, sha := range strings.Fields(out) {
			if i < len(batch) {
				shas[batch[i]] = sha
			}
		}
	}
	for _, entry := range entries {
		if _, ok := shas[entry.path]; ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(tree, entry.path))
		if err != nil {
			return err
		}
		out, err := archiveOK(ctx, tree, env, 0, data, "hash-object", "-w", "--no-filters", "--stdin")
		if err != nil {
			return err
		}
		shas[entry.path] = strings.TrimSpace(out)
	}
	var info bytes.Buffer
	for _, entry := range entries {
		fmt.Fprintf(&info, "%s %s\t%s\x00", entry.mode, shas[entry.path], entry.path)
	}
	_, err = archiveOK(ctx, tree, env, 0, info.Bytes(), "update-index", "-z", "--index-info")
	return err
}

// writeRaw writes regular files from the archive index directly to dest without filter or line-ending conversion.
func writeRaw(ctx context.Context, dest string, env map[string]string) error {
	entries, err := regularEntries(ctx, dest, env)
	if err != nil || len(entries) == 0 {
		return err
	}
	var request bytes.Buffer
	for _, entry := range entries {
		request.WriteString(entry.sha)
		request.WriteByte('\n')
	}
	text, err := archiveOK(ctx, dest, env, 0, request.Bytes(), "cat-file", "--batch")
	if err != nil {
		return err
	}
	destReal := fsx.Resolved(dest)
	out := []byte(text)
	pos := 0
	for _, entry := range entries {
		end := bytes.IndexByte(out[pos:], '\n')
		if end < 0 {
			return errors.New("Git archive entry is missing a header.")
		}
		header := strings.Fields(string(out[pos : pos+end]))
		if len(header) < 3 {
			return errors.New("Git archive header has fewer than three fields.")
		}
		size, err := strconv.Atoi(header[2])
		if err != nil {
			return err
		}
		if size < 0 {
			return errors.New("Git archive header has a negative size.")
		}
		start := pos + end + 1
		if start > len(out) || size > len(out)-start {
			return io.ErrUnexpectedEOF
		}
		body := out[start : start+size]
		pos = min(start+size+1, len(out))
		rel := filepath.FromSlash(entry.path)
		if filepath.IsAbs(rel) || !filepath.IsLocal(rel) {
			return fmt.Errorf("The archive entry %s points outside the restored folder, so the restore stopped.", entry.path)
		}
		target := filepath.Join(dest, rel)
		if !fsx.Within(target, dest) {
			return fmt.Errorf("The archive entry %s points outside the restored folder, so the restore stopped.", entry.path)
		}
		// Reject any intermediate directory component that is a symbolic link before creating subdirectories.
		cur := dest
		for _, seg := range strings.Split(filepath.ToSlash(rel), "/") {
			if seg == "" || seg == "." {
				continue
			}
			next := filepath.Join(cur, seg)
			if next == target {
				break
			}
			if st, lerr := os.Lstat(next); lerr == nil && st.Mode()&fs.ModeSymlink != 0 {
				return fmt.Errorf("The archive entry %s passes through the symbolic link %s, so the restore stopped. Remove the link and restore again.", entry.path, seg)
			}
			cur = next
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o777); err != nil {
			return err
		}
		if !fsx.Within(fsx.Resolved(filepath.Dir(target)), destReal) {
			return fmt.Errorf("The archive entry %s points outside the restored folder, so the restore stopped.", entry.path)
		}
		info, statErr := os.Lstat(target)
		if statErr == nil && info.Mode()&fs.ModeSymlink != 0 {
			if err := os.Remove(target); err != nil {
				return err
			}
			statErr = fs.ErrNotExist
		}
		if err := os.WriteFile(target, body, 0o666); err != nil {
			return err
		}
		if statErr == nil && info.Mode().IsRegular() {
			if err := os.Chmod(target, info.Mode()); err != nil {
				return err
			}
		}
	}
	return nil
}

var refUnsafe = lazyRegexp(`[^A-Za-z0-9._-]+`)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// RefSafe sanitizes name into a valid git ref component.
func RefSafe(name string) string {
	safe := strings.Trim(refUnsafe().ReplaceAllString(name, "-"), "-.")
	if safe == "" {
		safe = "tree"
	}
	return strings.TrimSuffix(strings.ReplaceAll(safe, "..", "-"), ".lock")
}

// untracked lists non-ignored untracked file paths in tree.
func untracked(ctx context.Context, tree string, env map[string]string) ([]string, error) {
	out, err := archiveOK(ctx, tree, env, 0, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, path := range strings.Split(out, "\x00") {
		if path != "" {
			paths = append(paths, path)
		}
	}
	return paths, nil
}

// SubmoduleReason prefixes blocker messages caused by submodules.
const SubmoduleReason = "the submodule "

// SubmoduleWork reports whether tree has submodule repositories or uncommitted gitlink state that cannot be safely archived.
func SubmoduleWork(ctx context.Context, tree string, gitlinks bool) (string, error) {
	env, err := archiveEnv(ctx, tree, "")
	if err != nil {
		return "", err
	}
	env = lockless(env)
	gitDir, err := archiveOK(ctx, tree, env, 0, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	modules := filepath.Join(strings.TrimRight(gitDir, "\r\n"), "modules")
	if entries, err := os.ReadDir(modules); err == nil && len(entries) > 0 {
		return fmt.Sprintf("%srepositories in %s would be deleted with it", SubmoduleReason, modules), nil
	}
	staged, err := archiveOK(ctx, tree, env, 0, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	for _, entry := range strings.Split(staged, "\x00") {
		_, path, ok := strings.Cut(entry, "\t")
		if !strings.HasPrefix(entry, "160000 ") || !ok {
			continue
		}
		if gitlinks || fsx.Exists(filepath.Join(tree, path, ".git")) {
			return fmt.Sprintf("%s%s cannot be archived, because only its commit is recorded", SubmoduleReason, path), nil
		}
	}
	return "", nil
}

// StagedState returns a SHA-256 digest of tree's staged index entries.
func StagedState(tree string) (string, error) {
	ctx := context.Background()
	env, err := archiveEnv(ctx, tree, "")
	if err != nil {
		return "", err
	}
	return digestIndex(ctx, tree, env)
}

func digestIndex(ctx context.Context, tree string, env map[string]string) (string, error) {
	out, err := archiveOK(ctx, tree, lockless(env), 0, nil, "ls-files", "--stage", "-z")
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(out))
	return hex.EncodeToString(sum[:]), nil
}

// oversized returns untracked files in paths exceeding maxMB.
func oversized(tree string, paths []string, maxMB float64) []Skipped {
	if maxMB <= 0 {
		return nil
	}
	limit := maxMB * 1024 * 1024
	var skipped []Skipped
	for _, rel := range paths {
		if info, err := os.Lstat(filepath.Join(tree, rel)); err == nil && float64(info.Size()) > limit {
			skipped = append(skipped, Skipped{rel, info.Size()})
		}
	}
	return skipped
}

// Preflight checks whether archiving and removing tree would lose unarchivable data.
func Preflight(tree string, maxMB float64) *RemovalBlock {
	ctx := context.Background()
	env, err := archiveEnv(ctx, tree, "")
	var skipped []Skipped
	if err == nil {
		var paths []string
		if paths, err = untracked(ctx, tree, env); err == nil {
			skipped = oversized(tree, paths, maxMB)
		}
	}
	if err != nil {
		return &RemovalBlock{KeepUnarchivable, err.Error()}
	}
	return Blocker(ctx, tree, skipped, true)
}

// createRef atomically creates a unique archive ref under ArchivePrefix for name.
func createRef(ctx context.Context, repo, name, sha string, env map[string]string) (string, error) {
	base := ArchivePrefix + RefSafe(name)
	stamp := time.Now().Format("20060102T150405")
	refs := []string{base, base + "--" + stamp}
	for i := 2; i < 50; i++ {
		refs = append(refs, fmt.Sprintf("%s--%s-%d", base, stamp, i))
	}
	for _, ref := range refs {
		result, err := archiveRun(ctx, repo, env, 0, nil, "update-ref", "-m", "icebath worktree archive", ref, sha, "")
		if err != nil {
			return "", err
		}
		if result.Code == 0 {
			return ref, nil
		}
	}
	return "", &ArchiveError{"Failed to create archive ref for " + name + "."}
}

// Snapshot archives tree (tracked, staged, and untracked files) via a temporary index without modifying the worktree.
func Snapshot(repo, tree, reason string, maxMB float64) (*Archive, error) {
	ctx := context.Background()
	env, err := archiveEnv(ctx, tree, "")
	if err != nil {
		return nil, err
	}
	unsafe, err := SubmoduleWork(ctx, tree, true)
	if err != nil {
		return nil, err
	}
	if unsafe != "" {
		return nil, &ArchiveError{unsafe}
	}
	head, err := archiveOK(ctx, tree, env, 0, nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return nil, err
	}
	head = strings.TrimSpace(head)
	symbolic, err := archiveRun(ctx, tree, env, 0, nil, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return nil, err
	}
	// Read the full ref name verbatim so a tag with the same short name never collides.
	// Detached HEAD and non-UTF-8 branch names are omitted so restores stay detached and cleanup never targets an invalid name.
	branch, attached := strings.CutPrefix(strings.TrimRight(symbolic.Stdout, "\r\n"), "refs/heads/")
	switch {
	case !attached:
		branch = ""
	case !nameable(branch):
		log.Debug().Str("tree", tree).Str("branch", branch).Msg("Skipping branch metadata during archive because its name is not valid UTF-8")
		branch = ""
	}
	gitDir, err := archiveOK(ctx, tree, env, 0, nil, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return nil, err
	}
	gitDir = strings.TrimRight(gitDir, "\r\n")
	paths, err := untracked(ctx, tree, env)
	if err != nil {
		return nil, err
	}
	for _, path := range paths {
		if strings.HasSuffix(path, "/") {
			return nil, &ArchiveError{fmt.Sprintf("Untracked nested repository %s cannot be archived.", strings.TrimRight(path, "/"))}
		}
	}
	skipped := oversized(tree, paths, maxMB)
	token := fmt.Sprintf("icebath-archive-%d-%s", os.Getpid(), strings.ReplaceAll(uuid.NewString(), "-", "")[:8])
	index, pathspec := filepath.Join(gitDir, token+".index"), filepath.Join(gitDir, token+".pathspec")
	defer func() {
		for _, leftover := range []string{index, index + ".lock", pathspec} {
			os.Remove(leftover)
		}
	}()
	name := filepath.Base(tree)
	temp, err := archiveEnv(ctx, tree, index)
	if err != nil {
		return nil, err
	}
	if fsx.IsFile(filepath.Join(gitDir, "index")) {
		// The copy keeps the time of the worktree's index, without which git would take a link changed to a target of the same length in
		// the second the index recorded it for unchanged (git.Index); rehashRaw reads regular files again, but not links.
		kept, err := git.ReadIndex(filepath.Join(gitDir, "index"))
		if err != nil {
			return nil, err
		}
		if err := kept.CopyTo(index); err != nil {
			return nil, err
		}
	} else if _, err := archiveOK(ctx, tree, temp, 0, nil, "read-tree", head); err != nil {
		return nil, err
	}
	staged, err := digestIndex(ctx, tree, temp)
	if err != nil {
		return nil, err
	}
	indexTree, err := archiveOK(ctx, tree, temp, 0, nil, "write-tree")
	if err != nil {
		return nil, err
	}
	empty, err := archiveOK(ctx, tree, env, 0, []byte{}, "mktree")
	if err != nil {
		return nil, err
	}
	specs := []string{":(top)"}
	for _, s := range skipped {
		specs = append(specs, ":(top,exclude,literal)"+s.Path)
	}
	if err := os.WriteFile(pathspec, []byte(strings.Join(specs, "\x00")+"\x00"), 0o666); err != nil {
		return nil, err
	}
	_, err = rawAttrs(ctx, tree, temp, strings.TrimSpace(empty), "add", "-A", "--pathspec-from-file", pathspec, "--pathspec-file-nul")
	if err != nil {
		return nil, err
	}
	if err := rehashRaw(ctx, tree, temp); err != nil {
		return nil, err
	}
	workTree, err := archiveOK(ctx, tree, temp, 0, nil, "write-tree")
	if err != nil {
		return nil, err
	}
	indexCommit, err := archiveOK(ctx, tree, env, 0, nil, "commit-tree", strings.TrimSpace(indexTree), "-p", head, "-m", "index of "+name)
	if err != nil {
		return nil, err
	}
	meta := ArchiveMeta{Version: 1, Name: name, Path: tree, RepoRoot: repo, Branch: branch, Head: head, IndexCommit: strings.TrimSpace(indexCommit),
		Created: time.Now().Unix(), Reason: reason, Skipped: skipped}
	if meta.Skipped == nil {
		meta.Skipped = []Skipped{}
	}
	body, err := json.MarshalIndent(meta, "", " ")
	if err != nil {
		return nil, err
	}
	message := archiveSubject + name + "\n\n" + string(body) + "\n"
	sha, err := archiveOK(ctx, tree, env, 0, []byte(message), "commit-tree", strings.TrimSpace(workTree), "-p", head, "-p", meta.IndexCommit)
	if err != nil {
		return nil, err
	}
	sha = strings.TrimSpace(sha)
	ref, err := createRef(ctx, repo, name, sha, env)
	if err != nil {
		return nil, err
	}
	log.Info().Str("tree", tree).Str("ref", ref).Str("reason", reason).Msg("Archived worktree")
	return &Archive{Ref: ref, Name: strings.TrimPrefix(ref, ArchivePrefix), Sha: sha, Created: time.Unix(meta.Created, 0), Meta: meta, Staged: staged}, nil
}

// Archives lists worktree archives in repo, newest first.
func Archives(ctx context.Context, repo string) []Archive {
	env, err := archiveEnv(ctx, repo, "")
	if err != nil {
		return nil
	}
	out, err := archiveOK(ctx, repo, env, time.Minute, nil, "for-each-ref", "--sort=-creatordate",
		"--format=%(refname)%00%(objectname)%00%(creatordate:unix)%00%(contents:body)%00", ArchivePrefix)
	if err != nil {
		return nil
	}
	var archives []Archive
	for _, record := range strings.Split(out, "\x00\n") {
		fields := strings.Split(record, "\x00")
		if len(fields) < 4 || !strings.HasPrefix(fields[0], ArchivePrefix) {
			continue
		}
		var meta ArchiveMeta
		if start := strings.Index(fields[3], "{"); start >= 0 {
			json.Unmarshal([]byte(fields[3][start:]), &meta)
		}
		created := meta.Created
		if created == 0 {
			created, _ = strconv.ParseInt(fields[2], 10, 64)
		}
		archive := Archive{Ref: fields[0], Name: strings.TrimPrefix(fields[0], ArchivePrefix), Sha: fields[1], Meta: meta}
		if created > 0 {
			archive.Created = time.Unix(created, 0)
		}
		archives = append(archives, archive)
	}
	return archives
}

// Find returns the archive matching name or ref, or the newest archive for that worktree name.
func Find(repo, name string) *Archive {
	archives := Archives(context.Background(), repo)
	wanted := strings.TrimPrefix(name, ArchivePrefix)
	for i := range archives {
		if archives[i].Name == wanted {
			return &archives[i]
		}
	}
	for i := range archives {
		if archives[i].Meta.Name == name || archives[i].Name == RefSafe(name) {
			return &archives[i]
		}
	}
	return nil
}

// Expire deletes archives older than retentionDays (or lists them when dryRun is true). Archives for branches that still contain
// commits unreachable from any other ref (see held) are retained past expiration so those commits are never left unprotected.
func Expire(repo string, retentionDays float64, dryRun bool) ([]string, error) {
	if retentionDays <= 0 {
		return nil, nil
	}
	ctx := context.Background()
	cutoff := time.Now().Add(-time.Duration(retentionDays * 24 * float64(time.Hour)))
	var expired []Archive
	for _, archive := range Archives(ctx, repo) {
		if !archive.Created.IsZero() && archive.Created.Before(cutoff) {
			expired = append(expired, archive)
		}
	}
	expired = releasable(ctx, repo, expired)
	refs := []string{}
	if dryRun || len(expired) == 0 {
		for _, archive := range expired {
			refs = append(refs, archive.Ref)
		}
		return refs, nil
	}
	env, err := archiveEnv(ctx, repo, "")
	if err != nil {
		return nil, err
	}
	for _, archive := range expired {
		result, err := archiveRun(ctx, repo, env, 30*time.Second, nil, "update-ref", "--no-deref", "-d", "--", archive.Ref, archive.Sha)
		if err != nil {
			return nil, err
		}
		if result.Code == 0 {
			refs = append(refs, archive.Ref)
		}
	}
	return refs, nil
}

// releasable returns the expired archives eligible for deletion: those without a recorded branch, with a deleted branch, or with a branch
// tip reachable from another ref. Archives for branches with unique commits are retained and logged.
func releasable(ctx context.Context, repo string, expired []Archive) []Archive {
	if !slices.ContainsFunc(expired, func(archive Archive) bool { return archive.Meta.Branch != "" }) {
		return expired
	}
	env := plain()
	tips, listed := branchTips(ctx, repo, env)
	if !listed {
		log.Warn().Str("repo", repo).Msg("Kept expired worktree archives referencing a branch because git could not list branches")
		return slices.DeleteFunc(expired, func(archive Archive) bool { return archive.Meta.Branch != "" })
	}
	tipOf := make(map[string]string, len(tips))
	for _, branch := range tips {
		tipOf[branch.name] = branch.tip
	}
	return slices.DeleteFunc(expired, func(archive Archive) bool {
		branch := archive.Meta.Branch
		tip, exists := tipOf[branch]
		if branch == "" || !exists || held(ctx, repo, env, tip, keepers(tips, branch)) {
			return false
		}
		log.Info().Msg("Kept expired worktree archive " + archive.Ref + " because branch " + branch + " still has unmerged commits")
		return true
	})
}

// addArgs builds git worktree add arguments to restore branch if available, or detached HEAD otherwise (including when branch is not
// valid UTF-8, see nameable). Positional arguments follow -- so paths and branch names cannot be parsed as flags.
func addArgs(ctx context.Context, repo, dest, branch, head string, env map[string]string) ([]string, bool, error) {
	base := []string{"worktree", "add", "--no-checkout"}
	if branch != "" && nameable(branch) {
		tip, err := archiveRun(ctx, repo, env, 0, nil, "rev-parse", "--verify", "-q", "refs/heads/"+branch+"^{commit}")
		if err != nil {
			return nil, false, err
		}
		if tip.Code != 0 {
			return append(base, "-b", branch, "--", dest, head), false, nil
		}
		if strings.TrimSpace(tip.Stdout) == head {
			listing, err := archiveRun(ctx, repo, env, 0, nil, "worktree", "list", "--porcelain")
			if err != nil {
				return nil, false, err
			}
			if !slices.Contains(printed(listing.Stdout), "branch refs/heads/"+branch) {
				return append(base, "--", dest, branch), false, nil
			}
		}
	}
	return append(base, "--detach", "--", dest, head), true, nil
}

// Restored describes a worktree recreated from an archive.
type Restored struct {
	Path string
	// Branch checked out, or the original branch when restored detached
	Branch   string
	Detached bool
	Head     string
	Ref      string
	Skipped  []Skipped
}

// Restore recreates an archived worktree at target (or its original path) with exact file contents and index state, recording the
// repository in cfg's profile so that profile's periodic upkeep keeps its worktrees pruned.
func (w *Worktrees) Restore(ctx context.Context, cfg *config.Config, repo, name, target string) (*Restored, error) {
	archive := Find(repo, name)
	if archive == nil {
		return nil, &ArchiveError{"No worktree archive named " + name + ". Check /worktree for available archives."}
	}
	head := cmp.Or(archive.Meta.Head, archive.Sha+"^1")
	indexCommit := cmp.Or(archive.Meta.IndexCommit, archive.Sha+"^2")
	dest := cmp.Or(target, cmp.Or(archive.Meta.Path, filepath.Join(repo, ".worktrees", archive.Name)))
	dest, err := filepath.Abs(dest)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(dest); err == nil {
		entries, _ := os.ReadDir(dest)
		if !info.IsDir() || len(entries) > 0 {
			return nil, &ArchiveError{dest + " already exists. Specify another directory with --path."}
		}
	}
	// Run restore steps uncanceled to avoid leaving a partial worktree on request cancellation.
	steps := context.WithoutCancel(ctx)
	env, err := archiveEnv(steps, repo, "")
	if err != nil {
		return nil, err
	}
	args, detached, err := addArgs(steps, repo, dest, archive.Meta.Branch, head, env)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o777); err != nil {
		return nil, err
	}
	if _, err := archiveOK(steps, repo, env, 0, nil, args...); err != nil {
		return nil, err
	}
	tree, err := archiveEnv(steps, dest, "")
	if err != nil {
		return nil, err
	}
	empty, err := archiveOK(steps, dest, tree, 0, []byte{}, "mktree")
	if err != nil {
		return nil, err
	}
	if _, err := archiveOK(steps, dest, tree, 0, nil, "read-tree", archive.Sha+"^{tree}"); err != nil {
		return nil, err
	}
	if _, err := rawAttrs(steps, dest, tree, strings.TrimSpace(empty), "checkout-index", "-a", "-f"); err != nil {
		return nil, err
	}
	if err := writeRaw(steps, dest, tree); err != nil {
		return nil, err
	}
	if _, err := archiveOK(steps, dest, tree, 0, nil, "read-tree", indexCommit+"^{tree}"); err != nil {
		return nil, err
	}
	if _, err := archiveRun(steps, dest, tree, 0, nil, "update-index", "-q", "--refresh"); err != nil {
		return nil, err
	}
	w.Remember(cfg, repo)
	w.Hooks().Recorded(ctx, repo)
	return &Restored{Path: dest, Branch: archive.Meta.Branch, Detached: detached, Head: head, Ref: archive.Ref, Skipped: archive.Meta.Skipped}, nil
}
