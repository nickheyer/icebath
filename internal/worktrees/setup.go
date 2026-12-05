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

// A tree made for a session to work in
type Tree struct {
	Path   string `json:"path"`
	Branch string `json:"branch"`
	Repo   string `json:"repo_root"`
	// What it was branched from
	Base string `json:"-"`
}

// Sweeps what a failed worktree add left: the partial folder, its locked admin entry and its branch
func cleanupFailedAdd(repo, path, branch string) {
	quiet(repo, nil, 15*time.Second, "", "worktree", "unlock", path)
	quiet(repo, nil, 15*time.Second, "", "worktree", "remove", "--force", path)
	if fsx.Lexists(path) {
		if err := os.RemoveAll(path); err != nil {
			log.Debug().Err(err).Msg("cleanup after failed worktree add")
		}
	}
	quiet(repo, plain(), 15*time.Second, "", "worktree", "prune")
	quiet(repo, plain(), 15*time.Second, "", "branch", "-D", branch)
}

// Refspec that always writes the remote tracking ref, whatever the remote's fetch config says
func trackingRefspec(remote, branch string) string {
	return "+refs/heads/" + branch + ":refs/remotes/" + remote + "/" + branch
}

// Freshest base to branch a new tree from and how it was had: the upstream of the checked out branch, otherwise origin's default branch,
// fetched once in the environment of the profile's remote runs unless a fetch is recent. The local HEAD when none can be had
func base(repo string, env map[string]string, fetchTimeout, fresh time.Duration) (string, string) {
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

// Adds .worktrees/ to the repository's .gitignore when it isn't there, a failure logged at debug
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

// Adds the tree on its new branch, from the local HEAD again when the base fails, every failed attempt swept: the base it was made from
// and how, and whether it was made
func add(repo, path, branch, ref, label string, say func(string)) (string, string, bool) {
	env := repoEnv(context.Background(), repo)
	if env == nil {
		say("✗ The worktree could not be created because the repository's filter settings could not be read.")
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
			ref, label = "HEAD", "Your local HEAD, because the worktree could not be made from the remote base"
			result, err = create()
		}
		if err == nil && result.Code != 0 {
			cleanupFailedAdd(repo, path, branch)
			say("✗ The worktree could not be made. git said: " + strings.TrimSpace(result.Stderr))
			return "", "", false
		}
	}
	if err != nil {
		cleanupFailedAdd(repo, path, branch)
		say("✗ The worktree could not be made: " + err.Error())
		return "", "", false
	}
	return ref, label, true
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// Asks for a tree: its name, none for a generated one, the process it is locked for, and whether it is a launch's own tree, kept for the
// session working in it once the launch ends and recorded so a resume makes it again
type Request struct {
	Name   string
	Owner  int
	Launch bool
}

// Create makes an isolated repository tree under .worktrees on its own icebath/<name> branch, from the newest base when the settings fetch
// first, with its .worktreeinclude entries copied in and locked for the owner. It returns the tree, or nil when it could not be created,
// and reports each step through say.
func (w *Worktrees) Create(ctx context.Context, cfg *config.Config, repo string, request Request, sync bool, say func(string)) *Tree {
	if repo == "" {
		say("✗ A worktree needs a git repository, and this folder is not in one.")
		say("  Change to your project folder, then run icebath -w again.")
		return nil
	}
	name := ""
	if request.Name != "" {
		// The name is a folder name and a branch ref's file name. File systems limit a name to 255 bytes and git adds .lock to a ref
		// it writes, so 250 characters fit both. The name has only ASCII characters, one byte each.
		name = strs.Head(strings.Trim(unsafeName.ReplaceAllString(request.Name, "-"), "-._"), 250)
	}
	if name == "" {
		name = "icebath-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	}
	branch := "icebath/" + name
	dir := filepath.Join(repo, ".worktrees")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		say("✗ The worktree could not be made: " + err.Error())
		return nil
	}
	path := filepath.Join(dir, name)
	if request.Name != "" && fsx.Lexists(path) {
		say("✗ The worktree " + path + " already exists.")
		say("  Choose another name, or remove it with `git worktree remove " + path + "`.")
		return nil
	}
	ignoreTrees(repo)
	ref, label := "HEAD", "Your local HEAD, because Fetch before branching is off in /settings under Tools › Worktrees"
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
	w.Hooks().Recorded(ctx, repo)
	tree := &Tree{Path: path, Branch: branch, Repo: repo, Base: ref}
	if request.Launch {
		w.Record(cfg, *tree)
	}
	say("✓ Made the worktree " + path + ".")
	say("  Branch: " + branch)
	say("  Base:   " + label)
	return tree
}
