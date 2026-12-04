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

// What one update is asked to do beyond what the settings say, the words alpha's icebath update took as flags
type Options struct {
	// Channel to follow for this update alone, empty for the install's
	Channel string
	// Branch whose newest build to take for this update alone, of a checkout the branch to bring in
	Branch string
	// What the backup before it takes, empty for what the settings of backups say: off, snapshot or full
	Backup string
	// Go ahead without asking first, though windows close, a server stops or the install moves back
	Yes bool
	// Leave the servers a service manager runs on the old program
	NoRestart bool
	// A checkout on another branch switches to the branch of its channel this time, whatever the settings say
	SwitchBranch bool
	// Changes set aside in a checkout stay set aside, for the user to put back
	KeepStash bool
	// How it was asked for: screen, slash, chat or service. And the profile of who asked
	By, Profile string
}

// A release or a commit an update would put in place
type Target struct {
	// Version as a user reads it, the tag, the commit, and the branch a checkout brings in
	Version, Tag, Commit, Branch string
	Published                    time.Time
	// Page of the release, where its notes are, and whether it is a prerelease
	Page       string
	Prerelease bool
	release    *release
}

// What an update would do, decided without changing anything
type Plan struct {
	Install install.Install
	// The running build
	Build install.Build
	Route string
	// Why the install does not update itself, empty when it does
	Refusal   string
	Following following
	// Channel the target is of, and the one asked for when that one is retired into it
	Channel, Retired string
	// Repository its releases come from
	Repository string
	Target     Target
	// Order of the target against the running build: 1 newer, 0 the same, -1 older. Commits it has that the running build lacks, -1 when
	// not known
	Order, Ahead int
	// The update puts the target in place, and moves back to an older one doing so
	Moves, Back bool
	// Why it stays on this build when it does not move, empty when it moves or there is nothing newer
	Waits string
	// How the new program is checked
	Checked string
	// Head of a channel of the archive it read, which a later read may never name older
	Sequence int64
}

// What an update would do now, changing nothing. A plan with a refusal for an install that does not update itself, an error a person
// reads when what the channel delivers can't be found
func (u *Updater) Plan(ctx context.Context, opts Options) (*Plan, error) {
	in := install.Current()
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
	gh := newGithub(r, httpx.Env(u.config.Getenv))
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
			return nil, errors.New("The channel " + follow.Channel + " was not signed by a key this build trusts, so it was not followed.")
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
		p.Waits = fmt.Sprintf("This build is newer than %s %s and waits for the next release. /update channel main follows every build "+
			"of main.", p.Channel, p.Target.Version)
	}
	return p, nil
}

// The release of the plan's channel and its order against the running build
func (u *Updater) planRelease(ctx context.Context, p *Plan, gh *github, branch string) error {
	var r *release
	var err error
	switch {
	case p.Target.Tag != "":
		if r, err = gh.tagged(ctx, p.Target.Tag); err == nil && r.Commit != p.Target.Commit {
			err = fmt.Errorf("The release %s and the channel %s point to different commits, so the release was not trusted.", r.Tag, p.Channel)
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
		// A build of a tree with changes is not the release of its commit
		p.Order = 1
	}
	return nil
}

// Order of the target against the running build, by their commits as GitHub compares them, otherwise by their versions. Commits the target
// has that the running build lacks, -1 when not known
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

// Heads of the channels of the archive this install read, newest by channel
func seenHeads() map[string]int64 {
	seen := map[string]int64{}
	data, err := os.ReadFile(filepath.Join(shared(install.ID()), "channels.json"))
	if err == nil {
		json.Unmarshal(data, &seen)
	}
	return seen
}

// Keeps the head of the channel the plan read, so a later read never takes an older one for the newest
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

// What the plan says, a line each
func (p *Plan) Said() []string {
	if p.Refusal != "" {
		return []string{p.Refusal}
	}
	lines := []string{"This icebath: " + p.Build.Line() + ".", "Channel: " + p.channelSaid() + "."}
	target := p.Channel + " " + cmp.Or(p.Target.Version, p.Target.Branch)
	if p.Target.Commit != "" {
		target += " (" + p.Target.Commit[:7] + ")"
	}
	switch {
	case p.Back:
		lines = append(lines, "The update moves back to "+target+", older than this build, because the channel was chosen.")
	case p.Moves && p.Ahead > 0:
		lines = append(lines, fmt.Sprintf("The update brings %s, %d commits newer.", target, p.Ahead))
	case p.Moves:
		lines = append(lines, "The update brings "+target+".")
	case p.Waits != "":
		lines = append(lines, p.Waits)
	default:
		lines = append(lines, "This is the newest build of "+p.Channel+": "+target+".")
	}
	if p.Moves && p.Route == routeCheckout {
		lines = append(lines, "It is built in the checkout at "+p.Install.Checkout+".")
	}
	if p.Moves && p.Route == routeRelease {
		lines = append(lines, p.Checked)
	}
	return lines
}

// The channel as a user reads it, with why the install follows it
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
