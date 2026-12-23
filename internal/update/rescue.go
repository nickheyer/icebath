package update

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/git"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Rescue refs keep commits reachable that an update moves a checkout away from, so git gc never collects them.
const (
	rescuePrefix = "refs/icebath-update-backups/"
	// rescueKept is how many of the newest rescue refs of each kind and branch stay.
	rescueKept = 10
	// rescueAge is how long a rescue ref stays before it expires, whatever the count.
	rescueAge = 30 * 24 * time.Hour
	// rescueStamp is the creation time format inside a rescue ref's name.
	rescueStamp = "20060102-150405"
)

// Rescue kinds.
const (
	// Commits made on a detached HEAD the update moved off.
	rescueDetached = "detached"
	// Local commits on the target branch that the target's history does not contain.
	rescueDiverged = "diverged"
	// A branch head that shares no ancestor with the target, such as after a re-init.
	rescueOrphan = "orphan"
)

// releaseRemote is the remote an update adds to a checkout whose origin is not the release repository, such as a fork.
const releaseRemote = "icebath-release"

// rescueRef writes a rescue ref of kind for commit and returns its name. label names the branch the commit was on, or the target
// branch for a detached HEAD.
func rescueRef(ctx context.Context, root, kind, label, commit string) (string, error) {
	ref := rescuePrefix + kind + "-" + refLabel(label) + "-" + time.Now().UTC().Format(rescueStamp) + "-" + commit[:min(12, len(commit))]
	if _, err := gitIn(ctx, root, "update-ref", ref, commit); err != nil {
		return "", err
	}
	pruneRescue(ctx, root, label)
	return ref, nil
}

// refLabel turns a branch name into one ref name segment.
func refLabel(label string) string {
	if label == "" {
		return "head"
	}
	return strings.NewReplacer("/", "-", " ", "-", ":", "-").Replace(label)
}

// pruneRescue expires rescue refs of label's branch: each kind keeps its newest rescueKept, and any older than rescueAge goes. A ref
// whose name carries no readable time is left alone. Each ref pins every object reachable from its commit, so a repeatedly rescued
// checkout would otherwise grow without bound.
func pruneRescue(ctx context.Context, root, label string) {
	cutoff := time.Now().Add(-rescueAge)
	var stale []string
	for _, kind := range []string{rescueDetached, rescueDiverged, rescueOrphan} {
		prefix := rescuePrefix + kind + "-" + refLabel(label) + "-"
		listed, err := gitIn(ctx, root, "for-each-ref", "--format=%(refname)", "--sort=refname", prefix+"*")
		if err != nil {
			continue
		}
		refs := git.Lines(listed)
		if len(refs) > rescueKept {
			stale = append(stale, refs[:len(refs)-rescueKept]...)
		}
		for _, ref := range refs {
			name := strings.TrimPrefix(ref, prefix)
			if len(name) < len(rescueStamp) {
				continue
			}
			if at, err := time.Parse(rescueStamp, name[:len(rescueStamp)]); err == nil && at.Before(cutoff) {
				stale = append(stale, ref)
			}
		}
	}
	slices.Sort(stale)
	for _, ref := range slices.Compact(stale) {
		gitIn(ctx, root, "update-ref", "-d", ref)
	}
}

// parkDetached keeps commits made on a detached HEAD reachable before the update moves HEAD off them. When HEAD is detached at a
// commit no ref contains (the update's own stash does not count, since it is dropped afterward), a rescue ref is written and named.
// When that write fails the update stops rather than orphan the work.
func (r *run) parkDetached(ctx context.Context, st *checkoutState) error {
	if st.branch != "" {
		return nil
	}
	holders, err := gitIn(ctx, st.root, "for-each-ref", "--contains", st.head, "--format=%(refname)")
	if err != nil || slices.ContainsFunc(git.Lines(holders), func(ref string) bool { return ref != "refs/stash" }) {
		return nil
	}
	ref, err := rescueRef(ctx, st.root, rescueDetached, cmpTarget(r.plan.Target), st.head)
	if err != nil {
		return fmt.Errorf("HEAD in %s is detached at %s, which no branch or tag contains, and backing it up failed, so the update "+
			"stopped before those commits were orphaned. Keep them with: git -C %s branch <name> %s", st.root, st.head[:12], st.root,
			st.head[:12])
	}
	count, _ := gitIn(ctx, st.root, "rev-list", "--count", st.head, "--not", "--branches", "--tags", "--remotes")
	r.step("checkout", true, fmt.Sprintf("Backed up %s made on the detached HEAD, which no branch contains, to %s before moving HEAD. "+
		"The backup expires after %d days. List them with: git log %s --not --branches --tags --remotes", commitsSaid(count), ref,
		int(rescueAge.Hours()/24), ref))
	return nil
}

// cmpTarget returns the label of an update target: its branch, or its tag or version.
func cmpTarget(t Target) string {
	switch {
	case t.Branch != "":
		return t.Branch
	case t.Tag != "":
		return t.Tag
	}
	return t.Version
}

// commitsSaid words a commit count printed by git rev-list.
func commitsSaid(count string) string {
	switch strings.TrimSpace(count) {
	case "", "0":
		return "commits"
	case "1":
		return "1 commit"
	}
	return strings.TrimSpace(count) + " commits"
}

// reconcile moves a branch whose history diverged from the target onto the target: the old head is parked behind a rescue ref first,
// then the branch is reset to the target commit. It runs only once the target is proven not to contain HEAD, so an ordinary
// fast-forward failure (a lock, a transport error) never reaches this path.
func (r *run) reconcile(ctx context.Context, st *checkoutState, branch, target string) error {
	kind := rescueDiverged
	if _, err := gitIn(ctx, st.root, "merge-base", "HEAD", target); err != nil {
		kind = rescueOrphan
	}
	head, err := gitIn(ctx, st.root, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	ref, err := rescueRef(ctx, st.root, kind, branch, head)
	if err != nil {
		return fmt.Errorf("Branch %s diverged from %s and backing up its head %s failed, so the checkout was not reset: %w", branch,
			r.plan.Channel, head[:12], err)
	}
	dropped, _ := gitIn(ctx, st.root, "rev-list", "--count", target+".."+head)
	if _, err := gitIn(ctx, st.root, "reset", "--hard", "-q", target); err != nil {
		return fmt.Errorf("Failed to reset %s to %s after backing it up to %s: %w", branch, target[:min(12, len(target))], ref, err)
	}
	said := "History of " + branch + " diverged from " + r.plan.Channel
	if kind == rescueOrphan {
		said = branch + " shares no history with " + r.plan.Channel
	}
	r.step("checkout", true, fmt.Sprintf("%s, so its head was backed up to %s and the branch was reset to %s. %s left the branch; "+
		"list them with: git log %s..%s. The backup expires after %d days.", said, ref, target[:min(12, len(target))],
		strs.Capital(commitsSaid(dropped)), target[:min(12, len(target))], ref, int(rescueAge.Hours()/24)))
	return nil
}

// enclosed refuses a checkout git resolves to another repository. With damaged git data git walks up to the nearest enclosing
// repository, such as a home folder kept in git, and every stash, reset and clean would then run on the files there.
func enclosed(ctx context.Context, root string) error {
	top, err := gitIn(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("git no longer recognizes the checkout at %s, so it cannot be updated in place. Clone it again, or reinstall "+
			"with the install script: %s", root, install.Installer())
	}
	if samePath(filepath.FromSlash(top), root) {
		return nil
	}
	return fmt.Errorf("git resolves the checkout at %s to the enclosing repository %s, so the checkout's own git data is damaged and "+
		"nothing was changed. Clone it again, or reinstall with the install script: %s", root, top, install.Installer())
}

// killedRun reports whether the latest update run of this installation that started before written ended unfinished with its process
// gone. That is the update's proof that a git lock written then was left by a killed update, not by a git someone is running.
func (r *run) killedRun(_ string, written time.Time) bool {
	for _, rec := range readReceipts(r.u.receipts(), r.id) {
		if rec.ID == r.receipt.ID || rec.Started.After(written) {
			continue
		}
		return (rec.Outcome == Going || rec.Outcome == Interrupted) && rec.PID != 0 && proc.Gone(rec.PID)
	}
	return false
}

// remote returns the remote an update fetches the release repository from: origin when it points there, another remote that does, or
// the release remote added for a checkout whose origin is a fork or a mirror.
func (r *run) remote(ctx context.Context, root string) (string, error) {
	want, err := parseRepo(r.plan.Repository)
	if err != nil {
		return "", err
	}
	listed, err := gitIn(ctx, root, "remote", "-v")
	if err != nil {
		return "", err
	}
	matching := ""
	var named []string
	for _, line := range git.Lines(listed) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		if !slices.Contains(named, fields[0]) {
			named = append(named, fields[0])
		}
		if got, err := parseRepo(fields[1]); err == nil && strings.EqualFold(got.Web, want.Web) {
			if fields[0] == "origin" {
				return "origin", nil
			}
			matching = cmp.Or(matching, fields[0])
		}
	}
	if matching != "" {
		return matching, nil
	}
	if slices.Contains(named, releaseRemote) {
		if _, err := gitIn(ctx, root, "remote", "set-url", releaseRemote, want.Web+".git"); err != nil {
			return "", err
		}
	} else if _, err := gitIn(ctx, root, "remote", "add", releaseRemote, want.Web+".git"); err != nil {
		return "", err
	}
	if slices.Contains(named, "origin") {
		r.step("remote", true, "Fetching releases from "+want.Web+" through the remote "+releaseRemote+" because origin points elsewhere, "+
			"such as a fork.")
	}
	return releaseRemote, nil
}

// fetchFailure words a failed git fetch: the diagnosis the user can act on, then git's own output.
func fetchFailure(root, remote, output string) error {
	output = strings.TrimSpace(output)
	lower := strings.ToLower(output)
	httpCode := func(codes ...string) bool {
		return slices.ContainsFunc(codes, func(code string) bool {
			return strings.Contains(output, "HTTP "+code) || strings.Contains(output, "returned error: "+code)
		})
	}
	var said string
	switch {
	case strings.Contains(lower, "fork bomb"):
		said = "git on PATH is a Git for Windows launcher that cannot find the real git, so every git command fails. Reinstall Git for " +
			"Windows, or put its libexec\\git-core folder on PATH."
	case httpCode("429") || strings.Contains(lower, "rate limit"):
		said = "GitHub is rate limiting requests or having an outage (HTTP 429). Try again in a few minutes."
	case httpCode("500", "502", "503", "504"):
		said = "GitHub appears to be having an outage. Check githubstatus.com and try again in a few minutes."
	case strings.Contains(output, "Could not resolve host") || strings.Contains(output, "unable to access"):
		said = "Network error: the remote repository cannot be reached. Check the network or proxy settings."
	case strings.Contains(output, "could not read Username") || strings.Contains(output, "terminal prompts disabled"):
		said = "GitHub asked for a sign-in on a fetch that needs none, which usually means an outage. Try again in a few minutes, and " +
			"check that git remote -v in " + root + " points at a public repository if it persists."
	case strings.Contains(output, "Authentication failed"):
		said = "Authentication failed. Check your git credentials or SSH key."
	case strings.Contains(output, "Permission denied (publickey)") || strings.Contains(output, "Host key verification failed"):
		said = "SSH authentication failed. Add your SSH key to GitHub, or switch " + remote + " to HTTPS with git remote set-url."
	case strings.Contains(output, "fatal: not a git repository"):
		said = "git does not recognize the checkout at " + root + ", so it cannot be updated in place. Clone it again, or reinstall with " +
			"the install script: " + install.Installer()
	default:
		said = "Failed to fetch updates from " + remote + "."
	}
	lines := strings.Split(output, "\n")
	if len(lines) > 15 {
		lines = append(lines[:15], fmt.Sprintf("... (%d more lines)", len(lines)-15))
	}
	if output == "" {
		return errors.New(said)
	}
	return errors.New(said + "\n" + strings.Join(lines, "\n"))
}
