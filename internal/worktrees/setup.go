package worktrees

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Tree describes a git worktree created for a session.
type Tree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Repo   string `json:"repo_root"`
	// Base ref or commit the worktree branched from
	Base string `json:"-"`
}

// cleanupFailedAdd removes partial directory, lock, and branch state from a failed worktree add.
func cleanupFailedAdd(repo, path, branch string) {
	quiet(repo, nil, 15*time.Second, "", "worktree", "unlock", path)
	quiet(repo, nil, 15*time.Second, "", "worktree", "remove", "--force", "--", path)
	if fsx.Lexists(path) {
		if err := os.RemoveAll(path); err != nil {
			log.Debug().Err(err).Msg("cleanup after failed worktree add")
		}
	}
	quiet(repo, plain(), 15*time.Second, "", "worktree", "prune")
	quiet(repo, plain(), 15*time.Second, "", "branch", "-D", "--", branch)
}

// trackingRefspec returns a refspec that updates the remote tracking ref regardless of fetch config.
func trackingRefspec(remote, branch string) string {
	return "+refs/heads/" + branch + ":refs/remotes/" + remote + "/" + branch
}

// base determines the freshest base ref (upstream, origin HEAD, or local HEAD), fetching if needed.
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
		gitDir := strings.TrimSpace(dir.Stdout)
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(repo, gitDir)
		}
		info, err := os.Stat(filepath.Join(gitDir, "FETCH_HEAD"))
		if err != nil {
			return 0, false
		}
		return max(0, time.Since(info.ModTime())), true
	}
	refresh := func(remote, branch, ref string) (string, string) {
		if age, ok := fetched(); ok && age < fresh && exists(ref) {
			return ref, fmt.Sprintf("%s, fetched %s ago", ref, strs.Span(age.Truncate(time.Second)))
		}
		result, err := try(fetchTimeout, "fetch", remote, trackingRefspec(remote, branch))
		reason := ""
		switch _, timed := errors.AsType[*git.TimeoutError](err); {
		case err == nil && result.Code == 0:
			return ref, ref + ", fetched just now"
		case err == nil:
			reason = "the fetch failed"
		case timed:
			reason = "the fetch took longer than " + strs.Span(fetchTimeout)
		default:
			reason = "the fetch could not run: " + strings.TrimRight(err.Error(), ".")
		}
		if exists(ref) {
			log.Debug().Msg("worktree base: " + reason + ", using cached " + ref)
			return ref, fmt.Sprintf("%s as last fetched, because %s", ref, reason)
		}
		return "HEAD", fmt.Sprintf("Your local HEAD, because %s and %s was never fetched", reason, ref)
	}
	upstream, err := try(20*time.Second, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		log.Debug().Err(err).Msg("worktree base: upstream resolution failed")
	} else if name := strings.TrimSpace(upstream.Stdout); upstream.Code == 0 && strings.Contains(name, "/") {
		remote, branch, _ := strings.Cut(name, "/")
		return refresh(remote, branch, name)
	}
	unreachable := "Your local HEAD, because the remote could not be reached"
	head, err := try(20*time.Second, "symbolic-ref", "--quiet", "refs/remotes/origin/HEAD")
	if err != nil {
		log.Debug().Err(err).Msg("worktree base: default-branch resolution failed")
		return "HEAD", unreachable
	}
	fallback := ""
	if head.Code == 0 {
		fallback = strings.Replace(strings.TrimSpace(head.Stdout), "refs/remotes/", "", 1)
	}
	if fallback == "" {
		shown, err := try(max(fetchTimeout, 5*time.Second), "remote", "show", "origin")
		if err != nil {
			log.Debug().Err(err).Msg("worktree base: default-branch resolution failed")
			return "HEAD", unreachable
		}
		for line := range strings.Lines(shown.Stdout) {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "HEAD branch:"); ok {
				if branch := strings.TrimSpace(rest); branch != "" && branch != "(unknown)" {
					fallback = "origin/" + branch
				}
				break
			}
		}
	}
	if strings.Contains(fallback, "/") {
		remote, branch, _ := strings.Cut(fallback, "/")
		return refresh(remote, branch, fallback)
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

// add creates the worktree at path on branch from ref, falling back to HEAD on failure.
func add(repo, path, branch, ref, label string, say func(string)) (string, string, bool) {
	env := repoEnv(context.Background(), repo)
	if env == nil {
		say("✗ Failed to create worktree: repository git filter settings could not be read.")
		return "", "", false
	}
	create := func(settings ...string) (*git.Result, error) {
		args := append(settings, "worktree", "add", path, "-b", branch, ref)
		return run(context.Background(), repo, env, 2*time.Minute, args...)
	}
	result, err := create("-c", "checkout.workers=8", "-c", "checkout.thresholdForParallelism=100")
	if err == nil && result.Code != 0 {
		if ref != "HEAD" {
			log.Warn().Str("error", strings.TrimSpace(result.Stderr)).Msg("worktree add from " + ref + " failed, retrying from local HEAD")
			cleanupFailedAdd(repo, path, branch)
			ref, label = "HEAD", "Your local HEAD, because creating the worktree from the remote base failed"
			result, err = create()
		}
		if err == nil && result.Code != 0 {
			cleanupFailedAdd(repo, path, branch)
			say("✗ Failed to create worktree: " + strings.TrimSpace(result.Stderr))
			return "", "", false
		}
	}
	if err != nil {
		cleanupFailedAdd(repo, path, branch)
		say("✗ Failed to create worktree: " + err.Error())
		return "", "", false
	}
	return ref, label, true
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Request specifies parameters for creating a new worktree.
type Request struct {
	Name   string
	Owner  int
	Launch bool
}

// Create creates an isolated worktree under .worktrees on icebath/<name>, copies .worktreeinclude entries, and locks it for the owner.
func (w *Worktrees) Create(ctx context.Context, cfg *config.Config, repo string, request Request, sync bool, say func(string)) *Tree {
	if repo == "" {
		say("✗ Not in a git repository, a worktree requires one.")
		say("  Change to your project directory and run icebath -w again.")
		return nil
	}
	name := ""
	if request.Name != "" {
		// Cap at 250 ASCII bytes so both filesystem limits (255 bytes) and git .lock suffixes fit.
		name = strs.Head(strings.Trim(unsafeName.ReplaceAllString(request.Name, "-"), "-._"), 250)
	}
	if name == "" {
		name = "icebath-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	branch := "icebath/" + name
	dir := filepath.Join(repo, ".worktrees")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		say("✗ Failed to create worktree: " + err.Error())
		return nil
	}
	path := filepath.Join(dir, name)
	if request.Name != "" && fsx.Lexists(path) {
		say("✗ Worktree " + path + " already exists.")
		say("  Choose another name, or remove it with `git worktree remove " + path + "`.")
		return nil
	}
	ignoreTrees(repo)
	ref, label := "HEAD", "Your local HEAD, because Fetch upstream is off in /settings under Tools › Worktrees"
	if sync {
		ref, label = base(repo, w.remote(context.Background(), cfg), 5*time.Second, 5*time.Minute)
	}
	ref, label, ok := add(repo, path, branch, ref, label, say)
	if !ok {
		return nil
	}
	copyIncludes(repo, path)
	reason := w.pidLock(request.Owner, request.Launch)
	if _, err := run(context.Background(), repo, nil, 10*time.Second, "worktree", "lock", "--reason", reason, path); err != nil {
		log.Debug().Err(err).Msg("git worktree lock failed (non-fatal)")
	} else {
		log.Debug().Str("tree", path).Int("pid", request.Owner).Msg("Worktree locked")
	}
	w.Remember(cfg, repo)
	w.Hooks().Recorded(ctx, repo)
	tree := &Tree{Path: path, Branch: branch, Repo: repo, Base: ref}
	if request.Launch {
		w.Record(cfg, *tree)
	}
	say("✓ Created worktree " + path + ".")
	say("  Branch: " + branch)
	say("  Base:   " + label)
	return tree
}
