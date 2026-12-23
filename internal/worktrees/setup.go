package worktrees

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Tree describes a git worktree created for a session.
type Tree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Repo   string `json:"repo_root"`
	// Base ref or commit the worktree branched from
	Base string `json:"-"`
}

// cleanupFailedAdd removes what a failed worktree add left in path, the folder the caller made for it (see claim): the partial
// checkout, its lock and its registration. It also deletes fresh, the branch the add made, only while that still points at start, the
// commit it was made from. An add onto a branch that already existed passes "" for fresh, so a branch the add did not make is never
// deleted.
func cleanupFailedAdd(repo, path, fresh, start string) {
	quiet(repo, nil, 15*time.Second, "", "worktree", "unlock", path)
	quiet(repo, nil, 15*time.Second, "", "worktree", "remove", "--force", "--", path)
	if fsx.Lexists(path) {
		if err := os.RemoveAll(path); err != nil {
			log.Debug().Err(err).Msg("cleanup after failed worktree add")
		}
	}
	quiet(repo, plain(), 15*time.Second, "", "worktree", "prune")
	if fresh == "" {
		return
	}
	if gone, why := deleteAt(context.Background(), repo, fresh, start, 15*time.Second); !gone {
		log.Debug().Str("branch", fresh).Msg("Did not delete branch after failed worktree add because " + why)
	}
}

// branchExists reports whether repo has a local branch named branch, and false with an error when git could not tell.
func branchExists(ctx context.Context, repo, branch string) (bool, error) {
	result, err := run(ctx, repo, plain(), 15*time.Second, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return false, err
	}
	return result.Code == 0, nil
}

// claim makes an empty folder under repo's .worktrees for a new tree and returns it with the branch the tree gets: namespace followed
// by the folder's name. The folder is named name, or name with a random suffix when a folder, a branch or a registered worktree
// already has that name, so a new tree never takes over anything that is already there, and the caller owns the folder it gets back.
func claim(ctx context.Context, repo, name, namespace string) (string, string, error) {
	dir := filepath.Join(repo, ".worktrees")
	for attempt := range 20 {
		candidate := name
		if attempt > 0 {
			candidate = name + "-" + strs.Random(4)
		}
		path, branch := filepath.Join(dir, candidate), namespace+candidate
		if taken, err := branchExists(ctx, repo, branch); err != nil {
			return "", "", err
		} else if taken {
			continue
		}
		if _, listed, err := registration(repo, path); err != nil {
			return "", "", err
		} else if listed {
			continue
		}
		switch err := os.Mkdir(path, 0o777); {
		case err == nil:
			return path, branch, nil
		case !errors.Is(err, fs.ErrExist):
			return "", "", err
		}
	}
	return "", "", errors.New("No free worktree name like " + name + " was found. Remove unused worktrees in /worktree and try again.")
}

// base determines the freshest base ref (upstream, origin HEAD, or local HEAD), fetching if needed. Remote bases use full
// remote-tracking refs to prevent collisions with local branches or tags named like origin/main, using short names only in display labels.
func base(repo string, env map[string]string, fetchTimeout, fresh time.Duration) (string, string) {
	env = git.RepoEnv(context.Background(), env, repo)
	if env == nil {
		return "HEAD", "Your local HEAD, because repository git config could not be verified safely"
	}
	try := func(timeout time.Duration, args ...string) (*git.Result, error) {
		return run(context.Background(), repo, env, timeout, args...)
	}
	exists := func(ref string) bool {
		result, err := try(20*time.Second, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		return err == nil && result.Code == 0
	}
	fetched := func() (time.Duration, bool) {
		dir, err := try(20*time.Second, "rev-parse", "--git-dir")
		if err != nil || dir.Code != 0 {
			return 0, false
		}
		gitDir := strings.TrimRight(dir.Stdout, "\r\n")
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(repo, gitDir)
		}
		info, err := os.Stat(filepath.Join(gitDir, "FETCH_HEAD"))
		if err != nil {
			return 0, false
		}
		return max(0, time.Since(info.ModTime())), true
	}
	// The one line git printed, exactly, or "" when the command failed.
	single := func(timeout time.Duration, args ...string) (string, error) {
		result, err := try(timeout, args...)
		if err != nil || result.Code != 0 {
			return "", err
		}
		return strings.TrimRight(result.Stdout, "\r\n"), nil
	}
	// refresh fetches source, a branch ref of remote, into ref, its full remote-tracking ref, and labels the base by ref's short name.
	refresh := func(remote, source, ref string) (string, string) {
		label := strings.TrimPrefix(ref, "refs/remotes/")
		if age, ok := fetched(); ok && age < fresh && exists(ref) {
			return ref, fmt.Sprintf("%s, fetched %s ago", label, strs.Span(age.Truncate(time.Second)))
		}
		result, err := try(fetchTimeout, git.FetchArgs("--", remote, "+"+source+":"+ref)...)
		reason := ""
		switch _, timed := errors.AsType[*git.TimeoutError](err); {
		case err == nil && result.Code == 0:
			return ref, label + ", fetched just now"
		case err == nil:
			reason = "the fetch failed"
		case timed:
			reason = "the fetch took longer than " + strs.Span(fetchTimeout)
		default:
			reason = "the fetch could not run: " + strings.TrimRight(err.Error(), ".")
		}
		if exists(ref) {
			log.Debug().Msg("worktree base: " + reason + ", using cached " + label)
			return ref, fmt.Sprintf("%s as last fetched, because %s", label, reason)
		}
		return "HEAD", fmt.Sprintf("Your local HEAD, because %s and %s was never fetched", reason, label)
	}
	// Resolves the checked-out branch's configured remote, merge ref, and tracking ref (skipping local or URL-only upstreams).
	if head, err := single(20*time.Second, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		log.Debug().Err(err).Msg("worktree base: upstream resolution failed")
	} else if branch, ok := strings.CutPrefix(head, "refs/heads/"); ok && nameable(branch) {
		remote, _ := single(20*time.Second, "config", "--get", "branch."+branch+".remote")
		merge, _ := single(20*time.Second, "config", "--get", "branch."+branch+".merge")
		tracking, err := single(20*time.Second, "rev-parse", "--symbolic-full-name", "@{upstream}")
		if err != nil {
			log.Debug().Err(err).Msg("worktree base: upstream resolution failed")
		}
		// Skip option-like remote names from untrusted repository config so git never parses the remote name as a flag.
		if git.OptionLike(remote) {
			log.Debug().Str("remote", remote).Msg("worktree base: skipping fetch because upstream remote name starts with a dash")
		} else if remote != "" && remote != "." && strings.HasPrefix(merge, "refs/heads/") && strings.HasPrefix(tracking, "refs/remotes/") {
			return refresh(remote, merge, tracking)
		}
	}
	unreachable := "Your local HEAD, because the remote could not be reached"
	ref, err := single(20*time.Second, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	if err != nil {
		log.Debug().Err(err).Msg("worktree base: default-branch resolution failed")
		return "HEAD", unreachable
	}
	if branch, ok := strings.CutPrefix(ref, "refs/remotes/origin/"); ok && branch != "" && nameable(branch) {
		return refresh("origin", "refs/heads/"+branch, ref)
	}
	// Query origin's default branch via symbolic HEAD from ls-remote.
	listed, err := try(max(fetchTimeout, 5*time.Second), git.LsRemoteArgs("--symref", "--", "origin", "HEAD")...)
	if err != nil {
		log.Debug().Err(err).Msg("worktree base: default-branch resolution failed")
		return "HEAD", unreachable
	}
	if listed.Code != 0 {
		return "HEAD", unreachable
	}
	for _, line := range printed(listed.Stdout) {
		symbolic, isRef := strings.CutPrefix(line, "ref: ")
		target, ofHead := strings.CutSuffix(symbolic, "\tHEAD")
		branch, isBranch := strings.CutPrefix(target, "refs/heads/")
		if isRef && ofHead && isBranch && branch != "" && nameable(branch) {
			return refresh("origin", target, "refs/remotes/origin/"+branch)
		}
	}
	return "HEAD", unreachable
}

// ignoreTrees appends .worktrees/ to repo's .gitignore if not already present.
func ignoreTrees(repo string) {
	path := filepath.Join(repo, ".gitignore")
	existing := ""
	if data, err := os.ReadFile(path); err == nil {
		existing = strings.ToValidUTF8(strings.TrimPrefix(string(data), bom), "�")
	} else if !errors.Is(err, os.ErrNotExist) {
		log.Debug().Err(err).Msg("Could not update .gitignore")
		return
	}
	for line := range strings.Lines(existing) {
		if strings.TrimRight(line, "\r\n") == ".worktrees/" {
			return
		}
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Debug().Err(err).Msg("Could not update .gitignore")
		return
	}
	defer f.Close()
	text := ".worktrees/\n"
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		text = "\n" + text
	}
	if _, err := f.WriteString(text); err != nil {
		log.Debug().Err(err).Msg("Could not update .gitignore")
	}
}

// add checks the worktree out at path, a folder only this call uses (see claim), and returns what the tree started from with its
// label. A branch that already exists was kept when an earlier worktree with the same name was removed, pushed for a pull request or
// with commits that were never pushed, so the tree continues on it. A tree without such a branch gets branch as a new branch from
// ref, and from HEAD when that fails. A failed add leaves nothing behind, and never deletes a branch it did not make.
func add(repo, path, branch, ref, label string, say func(string)) (string, string, bool) {
	ctx := context.Background()
	env := repoEnv(ctx, repo)
	if env == nil {
		os.Remove(path)
		say("✗ Failed to create worktree: repository git filter settings could not be read.")
		return "", "", false
	}
	fast := []string{"-c", "checkout.workers=8", "-c", "checkout.thresholdForParallelism=100"}
	failure := func(result *git.Result, err error) string {
		switch {
		case err != nil:
			return err.Error()
		case result.Code != 0:
			return cmp.Or(strings.TrimSpace(result.Stderr), "git worktree add failed.")
		}
		return ""
	}
	exists, err := branchExists(ctx, repo, branch)
	if err != nil {
		os.Remove(path)
		say("✗ Failed to create worktree: " + err.Error())
		return "", "", false
	}
	if exists {
		if failed := failure(run(ctx, repo, env, 2*time.Minute, slices.Concat(fast, []string{"worktree", "add", "--", path, branch})...)); failed != "" {
			cleanupFailedAdd(repo, path, "", "")
			say("✗ Failed to create worktree on the existing branch " + branch + ": " + failed)
			return "", "", false
		}
		return "refs/heads/" + branch, "Branch " + branch + ", kept from an earlier worktree", true
	}
	// create makes the tree on a new branch from start, and after a failure removes what the attempt left, the new branch only while
	// it points at the commit start named.
	create := func(start string, settings []string) string {
		commit := ""
		if resolved, err := run(ctx, repo, env, 20*time.Second, "rev-parse", "--verify", "--quiet", start+"^{commit}"); err == nil && resolved.Code == 0 {
			commit = strings.TrimSpace(resolved.Stdout)
		}
		failed := failure(run(ctx, repo, env, 2*time.Minute, slices.Concat(settings, []string{"worktree", "add", "-b", branch, "--", path, start})...))
		if failed != "" {
			cleanupFailedAdd(repo, path, branch, commit)
		}
		return failed
	}
	failed := create(ref, fast)
	if failed != "" && ref != "HEAD" {
		log.Warn().Str("error", failed).Msg("worktree add from " + ref + " failed, retrying from local HEAD")
		// The cleanup removed the folder, so it is claimed again before the second attempt.
		if err := os.Mkdir(path, 0o777); err != nil {
			say("✗ Failed to create worktree: " + err.Error())
			return "", "", false
		}
		ref, label = "HEAD", "Your local HEAD, because creating the worktree from the remote base failed"
		failed = create(ref, nil)
	}
	if failed != "" {
		say("✗ Failed to create worktree: " + failed)
		return "", "", false
	}
	return ref, label, true
}

var unsafeName = lazyRegexp(`[^A-Za-z0-9._-]+`)

// Request specifies parameters for creating a new worktree.
type Request struct {
	// Name of the tree and its branch, or empty for a generated one
	Name string
	// Conversation that owns the tree, the ID of the first session of its compression chain, or empty for a tree this server process
	// holds until a session takes it (Own) or it is removed
	Session string
	// Started marks the tree a session starts in, rather than one made for it later
	Started bool
}

// Create creates an isolated worktree under .worktrees on icebath/<name>, copies .worktreeinclude entries, and locks it for its owner:
// the conversation the request names, which then owns the tree in cfg's profile's record, or this server process. A named tree
// continues on icebath/<name> when an earlier worktree with that name left the branch behind. What the tree branched from is kept in
// the returned tree's Base, and its description is said.
func (w *Worktrees) Create(ctx context.Context, cfg *config.Config, repo string, request Request, sync bool, say func(string)) *Tree {
	made := w.create(ctx, cfg, repo, request, sync, say)
	if made == nil {
		return nil
	}
	return &made.Tree
}

// create is Create returning the tree with how it was made: its owner, whether a session starts in it, and what it branched from.
func (w *Worktrees) create(ctx context.Context, cfg *config.Config, repo string, request Request, sync bool, say func(string)) *Owned {
	if repo == "" {
		say("✗ The folder is not inside a git repository, and a worktree needs one.")
		say("  Choose a folder inside a git repository, or make it one with git init.")
		return nil
	}
	name := ""
	if request.Name != "" {
		// Cap at 250 ASCII bytes so both filesystem limits (255 bytes) and git .lock suffixes fit.
		name = strs.Head(strings.Trim(unsafeName().ReplaceAllString(request.Name, "-"), "-._"), 250)
	}
	dir := filepath.Join(repo, ".worktrees")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		say("✗ Failed to create worktree: " + err.Error())
		return nil
	}
	// The tree's folder is made here, empty, so the checkout and any cleanup after a failed one only ever touch a folder this call made.
	var path, branch string
	if name == "" {
		var err error
		if path, branch, err = claim(ctx, repo, "icebath-"+strings.ReplaceAll(uuid.NewString(), "-", "")[:8], "icebath/"); err != nil {
			say("✗ Failed to create worktree: " + err.Error())
			return nil
		}
	} else {
		path, branch = filepath.Join(dir, name), "icebath/"+name
		_, listed, err := registration(repo, path)
		if err == nil && listed && !fsx.Lexists(path) {
			// git still lists a tree here although its folder is gone. The stale entry is cleared the way a rebuild clears it, and the
			// new tree continues on the branch the old tree left.
			quiet(repo, plain(), 15*time.Second, "", "worktree", "unlock", path)
			quiet(repo, plain(), 15*time.Second, "", "worktree", "prune")
		}
		if err == nil {
			err = os.Mkdir(path, 0o777)
		}
		switch {
		case errors.Is(err, fs.ErrExist):
			say("✗ Worktree " + path + " already exists.")
			say("  Choose another name, or remove it with `git worktree remove " + path + "`.")
			return nil
		case err != nil:
			say("✗ Failed to create worktree: " + err.Error())
			return nil
		}
	}
	ignoreTrees(repo)
	ref, label := "HEAD", "Your local HEAD, because Fetch upstream is off in /settings under Tools › Worktrees"
	// A tree that continues on a branch an earlier worktree left has no base to fetch.
	if kept, err := branchExists(ctx, repo, branch); sync && (err != nil || !kept) {
		ref, label = base(repo, w.remote(context.Background(), cfg), 5*time.Second, 5*time.Minute)
	}
	ref, label, ok := add(repo, path, branch, ref, label, say)
	if !ok {
		return nil
	}
	copyIncludes(repo, path)
	reason := w.processLock(request.Started)
	if request.Session != "" {
		reason = w.sessionLock(request.Session)
	}
	if _, err := run(context.Background(), repo, nil, 10*time.Second, "worktree", "lock", "--reason", reason, path); err != nil {
		log.Debug().Err(err).Msg("git worktree lock failed (non-fatal)")
	} else {
		log.Debug().Str("tree", path).Str("reason", reason).Msg("Worktree locked")
	}
	w.Remember(cfg, repo)
	w.Hooks().Recorded(ctx, repo)
	if request.Started {
		// A tree a session starts in has the repository's stale worktrees pruned at the next upkeep, which runs in the background.
		w.soon(cfg, repo)
	}
	made := &Owned{Tree: Tree{Path: path, Branch: branch, Repo: repo, Base: ref}, Session: request.Session, Started: request.Started,
		From: label, Made: time.Now()}
	if request.Session != "" {
		w.own(cfg, *made)
	}
	say("✓ Created worktree " + path + ".")
	say("  Branch: " + branch)
	say("  Base:   " + label)
	return made
}
