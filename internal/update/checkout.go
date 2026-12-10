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

// Timeouts for git commands and source builds.
const (
	gitTimeout   = 5 * time.Minute
	buildTimeout = 30 * time.Minute
)

// gitUnderWay maps git state files in .git to in-progress operations.
var gitUnderWay = []struct{ file, what string }{
	{"MERGE_HEAD", "merge"}, {"rebase-merge", "rebase"}, {"rebase-apply", "rebase"}, {"CHERRY_PICK_HEAD", "cherry-pick"},
	{"REVERT_HEAD", "revert"}, {"BISECT_LOG", "bisect"},
}

// personal lists user environment variables preserved for git fetches and Go builds.
var personal = []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "SSH_AUTH_SOCK", "GIT_SSH_COMMAND", "GIT_CONFIG_GLOBAL", "HTTPS_PROXY",
	"HTTP_PROXY", "ALL_PROXY", "NO_PROXY", "https_proxy", "http_proxy", "all_proxy", "no_proxy", "SSL_CERT_FILE", "SSL_CERT_DIR", "GOPATH",
	"GOROOT", "GOCACHE", "GOMODCACHE", "GOPROXY", "GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOSUMDB", "GOFLAGS", "GOTOOLCHAIN", "GOMEMLIMIT",
	"GOTMPDIR", "CC", "CXX", "PKG_CONFIG_PATH"}

// gitEnv builds a non-interactive environment for running git in a user checkout.
func gitEnv() map[string]string {
	env := proc.Machine(personal...)
	env["GIT_TERMINAL_PROMPT"] = "0"
	env["GIT_EDITOR"] = "true"
	env["GIT_MERGE_AUTOEDIT"] = "no"
	return env
}

// gitIn runs git in root and returns trimmed stdout or a formatted error.
func gitIn(ctx context.Context, root string, args ...string) (string, error) {
	result, err := git.Run(ctx, root, gitEnv(), gitTimeout, nil, args...)
	if err != nil {
		return "", fmt.Errorf("failed to run git %s in %s: %w", strings.Join(args, " "), root, err)
	}
	if result.Code != 0 {
		said := strings.TrimSpace(result.Stderr + "\n" + result.Stdout)
		return "", fmt.Errorf("git %s failed in %s: %s", strings.Join(args, " "), root, tail(said, 6))
	}
	return strings.TrimSpace(result.Stdout), nil
}

// tail returns up to the last n lines of text.
func tail(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

// planCheckout resolves the target commit and its comparison order against the checkout HEAD.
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
	// Commit not yet known to GitHub; check local ancestry after fetching.
	p.Order = 1
	if _, err := gitIn(ctx, root, "merge-base", "--is-ancestor", p.Target.Commit, head); err == nil {
		p.Order = -1
	}
	return nil
}

// checkoutState records the pre-update git state so failed updates can revert it.
type checkoutState struct {
	root, head, branch string
	// moved is the updated branch, from is its prior commit, and stash is the stashed commit.
	moved, from, stash string
	// made is true if moved was created by the update and should be deleted on undo.
	made bool
}

// buildCheckout fetches the target revision, moves the checkout, builds the binary, and returns the staged path and revert state.
func (r *run) buildCheckout(ctx context.Context) (string, *checkoutState, error) {
	p := r.plan
	root := p.Install.Checkout
	gitDir, err := gitIn(ctx, root, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", nil, err
	}
	for _, under := range gitUnderWay {
		if exists(filepath.Join(gitDir, under.file)) {
			return "", nil, fmt.Errorf("A git %s is in progress in %s. Finish or abort it before updating.", under.what, root)
		}
	}
	st := &checkoutState{root: root}
	if st.head, err = gitIn(ctx, root, "rev-parse", "HEAD"); err != nil {
		return "", nil, err
	}
	st.branch, _ = gitIn(ctx, root, "symbolic-ref", "--short", "-q", "HEAD")
	r.say("Fetching " + p.Target.Version + " into checkout " + root + "...")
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

// fetchCheckout fetches the target branch, tag, or commit from origin.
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
		return fmt.Errorf("Origin in checkout is missing commit %s for %s, so checkout was not modified.", p.Target.Commit,
			p.Channel)
	}
	return nil
}

// setAside stashes or discards uncommitted changes according to config.
func (r *run) setAside(ctx context.Context, st *checkoutState) error {
	if r.u.config.GetString(updatesconfig.LocalChanges) == updatesconfig.Discard {
		if _, err := gitIn(ctx, st.root, "reset", "--hard", "-q"); err != nil {
			return err
		}
		if _, err := gitIn(ctx, st.root, "clean", "-f", "-d", "-q"); err != nil {
			return err
		}
		r.step("changes", true, "Discarded uncommitted checkout changes per settings.")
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
	r.step("changes", true, "Stashed uncommitted checkout changes as "+stash[:7]+".")
	return nil
}

// move updates the checkout to the target commit or branch according to config.
func (r *run) move(ctx context.Context, st *checkoutState) error {
	p := r.plan
	target := p.Target.Branch
	if target == "" {
		if _, err := gitIn(ctx, st.root, "checkout", "-q", "--detach", p.Target.Commit); err != nil {
			return err
		}
		r.step("checkout", true, "Checked out "+p.Target.Version+" ("+p.Target.Commit[:7]+"), detached, leaving local branches unchanged.")
		return nil
	}
	if st.branch != target {
		choice := r.u.config.GetString(updatesconfig.OtherBranch)
		if r.opts.SwitchBranch {
			choice = updatesconfig.Switch
		}
		switch choice {
		case updatesconfig.Leave:
			return fmt.Errorf("Checkout is on %s instead of %s. Check out %s or run /update --switch-branch.",
				cmp.Or(st.branch, "a detached commit"), target, target)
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
			r.step("checkout", true, "Switched checkout from "+cmp.Or(st.branch, "a detached commit")+" to "+target+".")
		case updatesconfig.InPlace:
			if st.branch == "" {
				return errors.New("Checkout is on a detached commit and cannot be merged in place. Check out a branch first.")
			}
			st.moved, st.from = st.branch, st.head
			if _, err := gitIn(ctx, st.root, "merge", "--no-edit", "-q", "origin/"+target); err != nil {
				gitIn(ctx, st.root, "merge", "--abort")
				return fmt.Errorf("Commits from %s conflict with %s, so the checkout was not modified: %w", target,
					st.branch, err)
			}
			r.step("checkout", true, "Merged commits from "+target+" into "+st.branch+".")
			return nil
		}
	}
	if st.moved == "" {
		st.moved, st.from = target, st.head
	}
	if _, err := gitIn(ctx, st.root, "merge", "--ff-only", "-q", p.Target.Commit); err != nil {
		return fmt.Errorf("Branch %s has local commits not on %s, so fast-forward failed: %w", target, p.Channel, err)
	}
	r.step("checkout", true, "Fast-forwarded "+target+" to "+p.Target.Commit[:7]+".")
	return nil
}

// undo reverts the checkout to its pre-update branch, commit, and stashed changes.
func (r *run) undo(ctx context.Context, st *checkoutState) error {
	var errs []error
	if st.moved != "" && !st.made {
		// Reset only the branch moved by the update.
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
		return fmt.Errorf("Failed to fully revert checkout: %w", err)
	}
	r.step("checkout", true, "Reverted checkout to "+cmp.Or(st.branch, st.head[:7])+".")
	return nil
}

// restore reapplies or preserves stashed changes after building or reverting.
func (r *run) restore(ctx context.Context, st *checkoutState) error {
	if st.stash == "" {
		return nil
	}
	if r.opts.KeepStash {
		r.receipt.ask("changes", "Uncommitted changes remain stashed in "+st.root+" as "+st.stash[:7]+". Run git stash pop to restore them.")
		return nil
	}
	if _, err := gitIn(ctx, st.root, "stash", "pop", "--index", "-q"); err != nil {
		// Clean untracked files restored by a failed stash pop so the stash stays clean.
		gitIn(ctx, st.root, "reset", "--hard", "-q")
		gitIn(ctx, st.root, "clean", "-f", "-d", "-q")
		r.receipt.ask("changes", "Uncommitted changes conflict with the new code and remain stashed in "+st.root+" as "+
			st.stash[:7]+". Run git stash pop and resolve conflicts.")
		r.say("Uncommitted changes conflict with the new code and remain stashed. Run git stash pop to restore them.")
		return nil
	}
	st.stash = ""
	r.step("changes", true, "Restored uncommitted changes.")
	return nil
}

// build compiles icebath from the checkout using the running build's flags and CGO settings, and verifies the resulting commit.
func (r *run) build(ctx context.Context, root string) (string, error) {
	b := r.plan.Build
	staged := install.Staged(r.plan.Install.Program)
	env := proc.Machine(personal...)
	program, err := exec.LookPath("go")
	if err != nil {
		return "", fmt.Errorf("Go toolchain not found on PATH for building in %s. Install the Go version from go.mod.", root)
	}
	if b.CGO != "" {
		env["CGO_ENABLED"] = b.CGO
	}
	args := []string{"build", "-trimpath", "-o", staged}
	if b.Tags != "" {
		args = append(args, "-tags", b.Tags)
	}
	// Preserve stripped debug flags when -trimpath omits explicit -ldflags.
	flags := b.Flags
	if flags == "" && b.Trimmed {
		flags = "-s -w"
	}
	if flags != "" {
		args = append(args, "-ldflags", flags)
	}
	args = append(args, "./cmd/icebath")
	r.say("Building icebath in " + root + "...")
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
			return "", fmt.Errorf("Build in %s timed out after %s.", root, buildTimeout)
		}
		return "", fmt.Errorf("Build in %s failed:\n%s", root, tail(out.String(), 20))
	}
	built, err := install.Read(staged)
	if err != nil {
		os.Remove(staged)
		return "", err
	}
	head, _ := gitIn(ctx, root, "rev-parse", "HEAD")
	if built.Commit != "" && head != "" && built.Commit != head {
		os.Remove(staged)
		return "", fmt.Errorf("Binary built in %s reports commit %s, expected %s.", root, built.Commit, head)
	}
	r.step("build", true, "Built "+built.Shown()+" in "+root+".")
	return staged, nil
}
