package update

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Options overrides update configuration for a single update run.
type Options struct {
	// Channel overrides the configured update channel for this run.
	Channel string
	// Branch overrides the target branch (or source checkout branch) for this run.
	Branch string
	// Backup selects the pre-update backup mode (off, snapshot, or full).
	Backup string
	// Yes skips interactive confirmation prompts.
	Yes bool
	// NoRestart skips restarting supervised servers.
	NoRestart bool
	// SwitchBranch switches the source checkout to the channel branch.
	SwitchBranch bool
	// KeepStash leaves stashed checkout changes in git stash after the update.
	KeepStash bool
	// Force stops the processes the update closes or restarts at once, interrupting their active work and killing any that do not exit
	// promptly, instead of waiting for the work to finish.
	Force bool
	// By records the trigger source (screen, slash, chat, or service); Profile records the caller profile.
	By, Profile string
	// Session is the session the command ran in, so the chat it came from, if any, is told once icebath is back after the restart.
	Session string
}

// Target describes the release or commit to install.
type Target struct {
	// Target version, tag, commit, and branch metadata.
	Version, Tag, Commit, Branch string
	Published                    time.Time
	// Page is the release notes URL; Prerelease indicates a pre-release build.
	Page       string
	Prerelease bool
	release    *release
}

// Plan describes what an update would do without modifying disk state.
type Plan struct {
	Install install.Install
	// Running build metadata.
	Build install.Build
	Route string
	// Refusal explains why self-update is unavailable, if blocked.
	Refusal   string
	Following following
	// Channel is the target channel; Retired is the original channel if redirected.
	Channel, Retired string
	// Repository is the release repository URL.
	Repository string
	Target     Target
	// Order compares target to the running build (1 newer, 0 equal, -1 older); Ahead is commits ahead (-1 if unknown).
	Order, Ahead int
	// Moves is true when the update would change the binary; Back is true on a downgrade.
	Moves, Back bool
	// Waits explains why an update is skipped when not moving.
	Waits string
	// Checked describes how the new binary is verified.
	Checked string
	// Sequence is the archive channel sequence number to prevent rollbacks.
	Sequence int64
}

// Plan computes an update plan without modifying disk state. Self-update blocks are returned in Plan.Refusal.
func (u *Updater) Plan(ctx context.Context, opts Options) (*Plan, error) {
	return u.plan(ctx, install.Current(), opts)
}

// plan is Plan for the installation in, which a caller that already inspected it passes on instead of asking the package managers
// again.
func (u *Updater) plan(ctx context.Context, in install.Install, opts Options) (*Plan, error) {
	p := &Plan{Install: in, Build: install.Running(), Route: route(in), Checked: install.Checked(), Ahead: -1}
	if r := refusal(in, u.config); r != nil {
		p.Refusal = r.Words
		return p, nil
	}
	follow, err := u.following(in, opts.Channel)
	if err != nil {
		return nil, err
	}
	p.Following, p.Channel = follow, follow.Channel
	p.Repository = u.repository(in)
	r, err := parseRepo(p.Repository)
	if err != nil {
		return nil, err
	}
	gh := u.github(r)
	branch, pinned := strings.TrimSpace(opts.Branch), false
	switch {
	case branch != "":
		p.Channel = Main
	case follow.Channel == Stable:
		pinned = true
	case follow.Channel == Main:
		branch = "main"
	default:
		a, err := newArchive(u.config.GetString(updatesconfig.Archive), r, httpx.Env(u.config.Getenv))
		if err != nil {
			return nil, err
		}
		got, err := a.resolve(ctx, follow.Channel, seenHeads()[follow.Channel])
		if err != nil {
			return nil, err
		}
		p.Channel = got.Channel
		if got.retired() {
			p.Retired = got.Asked
		}
		if got.Build != nil {
			p.Target = Target{Version: strings.TrimPrefix(got.Build.Version, "v"), Tag: got.Build.Tag, Commit: got.Build.Commit}
			p.Sequence, pinned = got.Build.Sequence, true
		} else {
			branch = got.Branch
		}
		if install.Keyed() && !got.Signed {
			return nil, errors.New("Channel " + follow.Channel + " is not signed by a trusted key and was rejected.")
		}
	}
	if p.Route == routeCheckout {
		err = u.planCheckout(ctx, p, gh, branch)
	} else {
		err = u.planRelease(ctx, p, gh, branch)
	}
	if err != nil {
		return nil, err
	}
	p.Target.Branch = branch
	switch {
	case p.Order > 0:
		p.Moves = true
	case p.Order < 0 && pinned && follow.Chosen:
		p.Moves, p.Back = true, true
	case p.Order < 0:
		p.Waits = fmt.Sprintf("Running build is newer than %s %s, so updates wait for the next release. Run /update channel main to follow "+
			"main-branch builds.", p.Channel, p.Target.Version)
	}
	return p, nil
}

// planRelease resolves the target release and its order relative to the running build.
func (u *Updater) planRelease(ctx context.Context, p *Plan, gh *github, branch string) error {
	var r *release
	var err error
	switch {
	case p.Target.Tag != "":
		if r, err = gh.tagged(ctx, p.Target.Tag); err == nil && r.Commit != p.Target.Commit {
			err = fmt.Errorf("Release %s and channel %s point to different commits, so the release was rejected.", r.Tag, p.Channel)
		}
	case branch != "":
		r, err = gh.branched(ctx, branch)
	default:
		r, err = gh.latest(ctx)
	}
	if err != nil {
		return err
	}
	p.Target = Target{Version: r.version(), Tag: r.Tag, Commit: r.Commit, Published: r.Published, Page: r.Page, Prerelease: r.Prerelease,
		release: r}
	p.Order, p.Ahead = order(ctx, gh, p.Build.Commit, p.Build.Version, r.Commit, r.Tag)
	if p.Build.Modified && p.Order == 0 {
		// Treat dirty source builds as update targets relative to the same commit.
		p.Order = 1
	}
	return nil
}

// order compares target commit or version against the running build, returning (-1..1, commits ahead).
func order(ctx context.Context, gh *github, commit, version, targetCommit, targetVersion string) (int, int) {
	if commit != "" && commit == targetCommit {
		return 0, 0
	}
	if commit != "" && targetCommit != "" {
		status, ahead, err := gh.compare(ctx, commit, targetCommit)
		if err == nil {
			switch status {
			case "identical":
				return 0, 0
			case "ahead", "diverged":
				return 1, ahead
			case "behind":
				return -1, 0
			}
		}
	}
	return cmp.Compare(install.Compare(targetVersion, version), 0), -1
}

// seenHeads loads the highest observed channel archive sequence per channel.
func seenHeads() map[string]int64 {
	seen := map[string]int64{}
	data, err := os.ReadFile(filepath.Join(shared(install.ID()), "channels.json"))
	if err == nil {
		json.Unmarshal(data, &seen)
	}
	return seen
}

// saw persists the observed channel sequence to prevent future rollbacks.
func (p *Plan) saw() {
	if p.Sequence == 0 || p.Following.Channel == "" {
		return
	}
	seen := seenHeads()
	if seen[p.Following.Channel] >= p.Sequence {
		return
	}
	seen[p.Following.Channel] = p.Sequence
	if data, err := json.Marshal(seen); err == nil {
		fsx.Write(filepath.Join(shared(install.ID()), "channels.json"), data, 0o600)
	}
}

// Said formats the update plan as summary lines.
func (p *Plan) Said() []string {
	if p.Refusal != "" {
		return []string{p.Refusal}
	}
	lines := []string{"Current build: " + p.Build.Line() + ".", "Channel: " + p.channelSaid() + "."}
	target := p.Channel + " " + cmp.Or(p.Target.Version, p.Target.Branch)
	if p.Target.Commit != "" {
		target += " (" + p.Target.Commit[:7] + ")"
	}
	switch {
	case p.Back:
		lines = append(lines, "This update will downgrade to "+target+" because the channel was explicitly selected.")
	case p.Moves && p.Ahead > 0:
		lines = append(lines, fmt.Sprintf("Update available: %s (%d commits ahead).", target, p.Ahead))
	case p.Moves:
		lines = append(lines, "Update available: "+target+".")
	case p.Waits != "":
		lines = append(lines, p.Waits)
	default:
		lines = append(lines, "Already on the latest build of "+p.Channel+": "+target+".")
	}
	if p.Moves && p.Route == routeCheckout {
		lines = append(lines, "Build location: "+p.Install.Checkout+".")
	}
	if p.Moves && p.Route == routeRelease {
		lines = append(lines, p.Checked)
	}
	return lines
}

// channelSaid formats the channel name and its selection source.
func (p *Plan) channelSaid() string {
	said := p.Following.Channel
	switch {
	case p.Retired != "":
		said = p.Retired + ", retired into " + p.Channel
	case p.Following.From == fromDefault:
		said += ", the default"
	case p.Following.From == fromAsked:
		said += ", for this update"
	}
	return said
}
