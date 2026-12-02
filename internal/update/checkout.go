package update

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/git"
	"github.com/nickheyer/icebath/v2/internal/install"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Longest a run of git in a checkout may take, and a build of icebath
const (
	gitTimeout   = 5 * time.Minute
	buildTimeout = 30 * time.Minute
)

// Files of a git folder that say a merge, rebase, cherry-pick, revert or bisect is under way, by what it is
var gitUnderWay = []struct{ file, what string }{
	{"MERGE_HEAD", "merge"}, {"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"CHERRY_PICK_HEAD", "cherry-pick"},
	{"REVERT_HEAD", "revert"}, {"BISECT_LOG", "bisect"},
}

// Variables of the person a fetch from their origin and a build of their checkout read besides this computer's: git's and ssh's config, the
// proxy and authorities of the network, and where Go keeps its toolchain, modules and builds
var personal = []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_CONFIG_GLOBAL", "HTTPS_PROXY",
	"HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR", "GOPATH",
	"GOROOT", "GOCACHE", "GOMODCACHE", "GOPROXY", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOSUMDB", "GOFLAGS", "GOTOOLCHAIN", "GOMEMLIMIT",
	"GOTMPDIR", "CC", "CXX", "PKG_CONFIG_PATH"}

// Environment of git in a checkout of the person's: this computer's variables and the person's of git, ssh and the network, with nothing
// ever asked at a terminal or in an editor
func gitEnv() map[string]string {
	env := proc.Machine(personal...)
	env["GIT_TERMINAL_PROMPT"] = "0"
	env["GIT_EDITOR"] = "true"
	env["GIT_MERGE_AUTOEDIT"] = "no"
	return env
}

// Runs git in the checkout; its trimmed output, or an error a person reads with what git said
func gitIn(ctx context.Context, root string, args ...string) (string, error) {
	result, err := git.Run(ctx, root, gitEnv(), gitTimeout, nil, args...)
	if err != nil {
		return "", fmt.Errorf("git %s could not run in %s: %w", strings.Join(args, " "), root, err)
	}
	if result.Code != 0 {
		said := strings.TrimSpace(result.Stderr + "\n" + result.Stdout)
		return "", fmt.Errorf("git %s failed in %s: %s", strings.Join(args, " "), root, tail(said, 6))
	}
	return strings.TrimSpace(result.Stdout), nil
}

// The last lines of a text, at most n
func tail(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// The target of a checkout and its order against what the checkout holds: the commit of the channel's release or the tip of its branch,
// ordered by GitHub's compare, else by git's own when the commit is in the checkout already
func (u *Updater) planCheckout(ctx context.Context, p *Plan, gh *github, branch string) error {
	root := p.Install.Checkout
	head, err := gitIn(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	switch {
	case p.Target.Commit != "":
	case branch != "":
		refs, err := gh.refs(ctx)
		if err != nil {
			return err
		}
		commit := refs["refs/heads/"+branch]
		if commit == "" {
			return fmt.Errorf("%s has no branch %s.", gh.repo.Web, branch)
		}
		p.Target = Target{Version: commit[:7], Commit: commit}
	default:
		r, err := gh.latest(ctx)
		if err != nil {
			return err
		}
		p.Target = Target{Version: r.version(), Tag: r.Tag, Commit: r.Commit, Published: r.Published, Page: r.Page, release: r}
	}
	if head == p.Target.Commit {
		p.Order, p.Ahead = 0, 0
		return nil
	}
	if status, ahead, err := gh.compare(ctx, head, p.Target.Commit); err == nil {
		switch status {
		case "identical":
			p.Order, p.Ahead = 0, 0
		case "ahead", "diverged":
			p.Order, p.Ahead = 1, ahead
		case "behind":
			p.Order = -1
		}
		return nil
	}
	// A commit of the checkout GitHub does not know: git answers once the target is in the checkout, and an update fetches it anyway
	p.Order = 1
	if _, err := gitIn(ctx, root, "merge-base", "--is-ancestor", p.Target.Commit, head); err == nil {
		p.Order = -1
	}
	return nil
}

// How a checkout stood before an update moved it, to put it back
type checkoutState struct {
	root, head, branch string
	// The branch the update moved, the commit that branch stood at before, and the stash of the changes it set aside, empty for none
	moved, from, stash string
	// The update made the branch it moved, which putting the checkout back takes away
	made bool
}

// Moves the checkout to the plan's target and builds the program there into the staged file beside the program; the staged program, and
// the undoing of the move, which also puts back the changes set aside. Nothing of the checkout is left moved when this fails
func (r *run) buildCheckout(ctx context.Context) (string, *checkoutState, error) {
	p := r.plan
	root := p.Install.Checkout
	gitDir, err := gitIn(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", nil, err
	}
	for _, under := range gitUnderWay {
		if exists(filepath.Join(gitDir, under.file)) {
			return "", nil, fmt.Errorf("A git %s is under way in %s. Finish it or abort it, then update again.", under.what, root)
		}
	}
	st := &checkoutState{root: root}
	if st.head, err = gitIn(ctx, root, "rev-parse", "HEAD"); err != nil {
		return "", nil, err
	}
	st.branch, _ = gitIn(ctx, root, "symbolic-ref", "--short", "-q", "HEAD")
	r.say("Fetching " + p.Target.Version + " into the checkout at " + root + "…")
	if err := r.fetchCheckout(ctx, root); err != nil {
		return "", nil, err
	}
	changes, err := gitIn(ctx, root, "status", "--porcelain")
	if err != nil {
		return "", nil, err
	}
	if changes != "" {
		if err := r.setAside(ctx, st); err != nil {
			return "", nil, err
		}
	}
	if err := r.move(ctx, st); err != nil {
		return "", nil, errors.Join(err, r.undo(ctx, st))
	}
	staged, err := r.build(ctx, root)
	if err != nil {
		return "", nil, errors.Join(err, r.undo(ctx, st))
	}
	return staged, st, nil
}

// Fetches what the plan's target needs from the checkout's origin: the branch, the tag, or the commit itself
func (r *run) fetchCheckout(ctx context.Context, root string) error {
	p := r.plan
	var refspec string
	switch {
	case p.Target.Branch != "":
		refspec = "+refs/heads/" + p.Target.Branch + ":refs/remotes/origin/" + p.Target.Branch
	case p.Target.Tag != "":
		refspec = "+refs/tags/" + p.Target.Tag + ":refs/tags/" + p.Target.Tag
	default:
		refspec = p.Target.Commit
	}
	if _, err := gitIn(ctx, root, "fetch", "--no-tags", "origin", refspec); err != nil {
		return err
	}
	if p.Target.Commit == "" {
		return nil
	}
	if _, err := gitIn(ctx, root, "cat-file", "-e", p.Target.Commit+"^{commit}"); err != nil {
		return fmt.Errorf("The checkout's origin did not give the commit %s of %s, so the checkout was left as it was.", p.Target.Commit,
			p.Channel)
	}
	return nil
}

// Sets the changes not committed aside, or throws them away, as the settings say: the same changes either way, edits of tracked files and
// files git does not track nor ignore
func (r *run) setAside(ctx context.Context, st *checkoutState) error {
	if r.u.config.GetString(updatesconfig.LocalChanges) == updatesconfig.Discard {
		if _, err := gitIn(ctx, st.root, "reset", "--hard", "-q"); err != nil {
			return err
		}
		if _, err := gitIn(ctx, st.root, "clean", "-f", "-d", "-q"); err != nil {
			return err
		}
		r.step("changes", true, "Threw away the changes not committed in the checkout, as the settings say.")
		return nil
	}
	if _, err := gitIn(ctx, st.root, "stash", "push", "--include-untracked", "-m", "icebath update "+r.receipt.ID); err != nil {
		return err
	}
	stash, err := gitIn(ctx, st.root, "rev-parse", "-q", "--verify", "refs/stash")
	if err != nil {
		return err
	}
	st.stash = stash
	r.step("changes", true, "Set the changes not committed in the checkout aside as "+stash[:7]+".")
	return nil
}

// Moves the checkout to the target: the commit of a release left detached, the person's branch as it is; a branch brought forward, the
// checkout switched to it first or the branch checked out brought to it, as the settings say
func (r *run) move(ctx context.Context, st *checkoutState) error {
	p := r.plan
	target := p.Target.Branch
	if target == "" {
		if _, err := gitIn(ctx, st.root, "checkout", "-q", "--detach", p.Target.Commit); err != nil {
			return err
		}
		r.step("checkout", true, "Checked out "+p.Target.Version+" ("+p.Target.Commit[:7]+"), detached; your branches are as they were.")
		return nil
	}
	if st.branch != target {
		choice := r.u.config.GetString(updatesconfig.OtherBranch)
		if r.opts.SwitchBranch {
			choice = updatesconfig.Switch
		}
		switch choice {
		case updatesconfig.Leave:
			return fmt.Errorf("The checkout is on %s rather than %s, which the update follows, and the settings say to leave it so. Check out "+
				"%s, or update with /update --switch-branch.", cmp.Or(st.branch, "a detached commit"), target, target)
		case updatesconfig.Switch:
			from, err := gitIn(ctx, st.root, "rev-parse", "-q", "--verify", "refs/heads/"+target)
			made := err != nil
			args := []string{"checkout", "-q", target}
			if made {
				args = []string{"checkout", "-q", "-b", target, "--track", "origin/" + target}
			}
			if _, err := gitIn(ctx, st.root, args...); err != nil {
				return err
			}
			st.moved, st.from, st.made = target, from, made
			r.step("checkout", true, "Switched the checkout from "+cmp.Or(st.branch, "a detached commit")+" to "+target+".")
		case updatesconfig.InPlace:
			if st.branch == "" {
				return errors.New("The checkout is on a detached commit, which an update in place can't bring forward. Check out a branch first.")
			}
			st.moved, st.from = st.branch, st.head
			if _, err := gitIn(ctx, st.root, "merge", "--no-edit", "-q", "origin/"+target); err != nil {
				gitIn(ctx, st.root, "merge", "--abort")
				return fmt.Errorf("The commits of %s don't merge into %s without conflicts, so the checkout was left as it was: %w", target,
					st.branch, err)
			}
			r.step("checkout", true, "Brought the commits of "+target+" into "+st.branch+".")
			return nil
		}
	}
	if st.moved == "" {
		st.moved, st.from = target, st.head
	}
	if _, err := gitIn(ctx, st.root, "merge", "--ff-only", "-q", p.Target.Commit); err != nil {
		return fmt.Errorf("The branch %s has commits %s lacks, so it can't be brought forward: %w", target, p.Channel, err)
	}
	r.step("checkout", true, "Brought "+target+" forward to "+p.Target.Commit[:7]+".")
	return nil
}

// Puts the checkout back as it stood before the update: the branch it moved back at the commit that branch stood at, a branch it made
// taken away, the checkout on the branch or commit it was on, and the changes set aside back
func (r *run) undo(ctx context.Context, st *checkoutState) error {
	var errs []error
	if st.moved != "" && !st.made {
		// Only the branch the update moved is reset, never one the checkout is on because it could not reach that one
		current, _ := gitIn(ctx, st.root, "symbolic-ref", "--short", "-q", "HEAD")
		var err error
		if current != st.moved {
			_, err = gitIn(ctx, st.root, "checkout", "-q", st.moved)
		}
		if err == nil {
			_, err = gitIn(ctx, st.root, "reset", "--hard", "-q", st.from)
		}
		errs = append(errs, err)
	}
	back := []string{"checkout", "-q", st.branch}
	if st.branch == "" {
		back = []string{"checkout", "-q", "--detach", st.head}
	}
	_, err := gitIn(ctx, st.root, back...)
	errs = append(errs, err)
	if st.made && err == nil {
		_, err := gitIn(ctx, st.root, "branch", "-q", "-D", st.moved)
		errs = append(errs, err)
	}
	errs = append(errs, r.restore(ctx, st))
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("The checkout could not be put back whole: %w", err)
	}
	r.step("checkout", true, "Put the checkout back on "+cmp.Or(st.branch, st.head[:7])+".")
	return nil
}

// Puts the changes set aside back, leaving them in the stash with words when they no longer fit, or when the person asked to keep them
// there
func (r *run) restore(ctx context.Context, st *checkoutState) error {
	if st.stash == "" {
		return nil
	}
	if r.opts.KeepStash {
		r.receipt.ask("changes", "Your changes not committed are set aside in the stash of "+st.root+" as "+st.stash[:7]+": git stash pop "+
			"puts them back.")
		return nil
	}
	if _, err := gitIn(ctx, st.root, "stash", "pop", "--index", "-q"); err != nil {
		// The stash took every file git does not track nor ignore, so such a file now is one the failed pop put back, which the stash
		// still holds and which would stop git stash pop from putting the changes back later
		gitIn(ctx, st.root, "reset", "--hard", "-q")
		gitIn(ctx, st.root, "clean", "-f", "-d", "-q")
		r.receipt.ask("changes", "Your changes not committed don't fit the new code, so they stay in the stash of "+st.root+" as "+
			st.stash[:7]+": put them back with git stash pop and settle the conflicts.")
		r.say("Your changes not committed don't fit the new code, so they stay in the stash: git stash pop puts them back.")
		return nil
	}
	st.stash = ""
	r.step("changes", true, "Put the changes not committed back.")
	return nil
}

// Builds icebath in the checkout into the staged file beside the program, with the tags, linker flags and CGO the running build had, and
// reads the built program back to see it is what the checkout holds
func (r *run) build(ctx context.Context, root string) (string, error) {
	b := r.plan.Build
	staged := install.Staged(r.plan.Install.Program)
	env := proc.Machine(personal...)
	program, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("Go is needed to build icebath in %s, and no go program is on the PATH. Install the Go that go.mod names.", root)
	}
	if b.CGO != "" {
		env["CGO_ENABLED"] = b.CGO
	}
	args := []string{"build", "-trimpath", "-o", staged}
	if b.Tags != "" {
		args = append(args, "-tags", b.Tags)
	}
	// A build with -trimpath records no linker flags, and the builds of a checkout that have it are the Makefile's, which strip the
	// debug tables
	flags := b.Flags
	if flags == "" && b.Trimmed {
		flags = "-s -w"
	}
	if flags != "" {
		args = append(args, "-ldflags", flags)
	}
	args = append(args, "./cmd/icebath")
	r.say("Building icebath in " + root + "…")
	ctx, cancel := context.WithTimeout(ctx, buildTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir, cmd.Env = root, proc.Environ(env)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	proc.HideWindow(cmd)
	if err := cmd.Run(); err != nil {
		os.Remove(staged)
		if ctx.Err() != nil {
			return "", fmt.Errorf("Building icebath in %s took longer than %s, so it was stopped.", root, buildTimeout)
		}
		return "", fmt.Errorf("Building icebath in %s failed:\n%s", root, tail(out.String(), 20))
	}
	built, err := install.Read(staged)
	if err != nil {
		os.Remove(staged)
		return "", err
	}
	head, _ := gitIn(ctx, root, "rev-parse", "HEAD")
	if built.Commit != "" && head != "" && built.Commit != head {
		os.Remove(staged)
		return "", fmt.Errorf("The program built in %s names the commit %s, not %s that the checkout holds.", root, built.Commit, head)
	}
	r.step("build", true, "Built "+built.Shown()+" in "+root+".")
	return staged, nil
}
