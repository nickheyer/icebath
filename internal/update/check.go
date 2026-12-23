package update

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/power"
	updatesconfig "github.com/lotekrelay/icebath/v2/internal/update/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// failedLookWait is the retry delay after a failed update check.
const failedLookWait = time.Hour

// Offer contains the results of the most recent update check.
type Offer struct {
	Checked time.Time `json:"checked"`
	// Failure is the error from a failed check, or empty on success.
	Failure string `json:"failure,omitempty"`
	// Build and Commit identify the running build that performed the check.
	Build   string `json:"build"`
	Commit  string `json:"commit,omitempty"`
	Channel string `json:"channel,omitempty"`
	// Channel target metadata.
	Version   string    `json:"version,omitempty"`
	Tag       string    `json:"tag,omitempty"`
	Target    string    `json:"target,omitempty"`
	Published time.Time `json:"published,omitzero"`
	Page      string    `json:"page,omitempty"`
	// Moves is true when an update would install the target; Back indicates a downgrade; Ahead is commits ahead (-1 if unknown).
	Moves bool `json:"moves"`
	Back  bool `json:"back,omitempty"`
	Ahead int  `json:"ahead"`
	// Waits explains why an update is deferred; Updating explains external update instructions.
	Waits    string `json:"waits,omitempty"`
	Updating string `json:"updating,omitempty"`
}

// Newer reports whether a newer version is available to install.
func (o Offer) Newer() bool {
	return o.Failure == "" && o.Version != "" && o.Moves && !o.Back
}

// Said formats the offer as a short user-facing summary.
func (o Offer) Said() string {
	switch {
	case o.Failure != "":
		return "Last update check failed: " + o.Failure
	case o.Version == "" && o.Updating != "":
		return o.Updating
	case o.Version == "":
		return "Update check has not run yet."
	case o.Updating != "" && o.Moves:
		return "icebath " + o.Version + " is available. " + o.Updating
	case o.Moves && o.Back:
		return "The " + o.Channel + " channel offers " + o.Version + ", which is older than the running build. Run /update to downgrade."
	case o.Moves:
		return "icebath " + o.Version + " is available. Run /update to install."
	case o.Waits != "":
		return o.Waits
	}
	return "Already on the latest version of " + o.Channel + "."
}

// offerPath returns the shared update check file path for an installation.
func offerPath(id string) string {
	return filepath.Join(shared(id), "check.json")
}

// Offered returns the cached update check result for the running build.
func (u *Updater) Offered() (Offer, bool) {
	return lastOffer()
}

// lastOffer reads the cached update check result if it matches the running build.
func lastOffer() (Offer, bool) {
	var o Offer
	data, err := os.ReadFile(offerPath(install.ID()))
	if err != nil || json.Unmarshal(data, &o) != nil {
		return Offer{}, false
	}
	b := install.Running()
	if o.Build != b.Version || o.Commit != b.Commit {
		return Offer{}, false
	}
	return o, true
}

// Check checks the active channel for updates and caches the result. Externally managed installs check the latest stable release. A
// check that ctx cancels records nothing, because a stop cut its answer short. A check that runs out of time records the failure. When
// time runs out before the package managers answer, the check stops there, since it knows the installation only in part.
func (u *Updater) Check(ctx context.Context) (Offer, error) {
	in, b := install.Of(ctx, install.Program()), install.Running()
	o := Offer{Checked: time.Now(), Build: b.Version, Commit: b.Commit, Ahead: -1}
	if errors.Is(ctx.Err(), context.Canceled) {
		return o, ctx.Err()
	}
	err := ctx.Err()
	if err == nil {
		if refused := u.refusal(in); refused != nil && refused.Code != codeFolder {
			err = u.checkRefused(ctx, in, b, refused, &o)
		} else {
			var p *Plan
			if p, err = u.plan(ctx, in, Options{}); err == nil {
				o.Channel, o.Version, o.Tag, o.Target, o.Published, o.Page = p.Channel, p.Target.Version, p.Target.Tag, p.Target.Commit,
					p.Target.Published, p.Target.Page
				o.Moves, o.Back, o.Ahead, o.Waits = p.Moves, p.Back, p.Ahead, p.Waits
				if refused != nil {
					o.Updating = refused.Words
				}
			}
		}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return o, ctx.Err()
	}
	if err != nil {
		o.Failure = err.Error()
	}
	before, had := u.Offered()
	if data, merr := json.Marshal(o); merr == nil {
		fsx.Write(offerPath(install.ID()), data, 0o600)
	}
	u.announce(before, had, o)
	return o, err
}

// announce tells the followers what a check changed: a newer version than the one that stood, or that an offer which stood is gone. A
// failed check retracts nothing, since it found nothing out.
func (u *Updater) announce(before Offer, had bool, o Offer) {
	switch {
	case o.Newer() && (!had || !before.Newer() || before.Version != o.Version):
		u.emit(Event{Kind: Offered, Text: o.Said(), Version: o.Version, At: o.Checked})
	case had && before.Newer() && !o.Newer() && o.Failure == "":
		u.emit(Event{Kind: None, Text: o.Said(), At: o.Checked})
	}
}

// checkRefused checks the latest stable release for externally managed installs and for a program that runs an icebath server in its
// own process, which learns that a newer icebath exists to build itself with.
func (u *Updater) checkRefused(ctx context.Context, in install.Install, b install.Build, refused *refused, o *Offer) error {
	looks := refused.Code == codeEmbedded || refused.Code == codeSteward && in.Method != install.Pinned
	if !looks {
		o.Updating = refused.Words
		return nil
	}
	r, err := parseRepo(u.repository(in))
	if err != nil {
		return err
	}
	latest, err := u.github(r).latest(ctx)
	if err != nil {
		return err
	}
	o.Channel, o.Version, o.Tag, o.Target, o.Published, o.Page = Stable, latest.version(), latest.Tag, latest.Commit, latest.Published, latest.Page
	o.Moves, o.Updating = install.Compare(latest.Tag, b.Version) > 0, refused.Words
	return nil
}

// lookIfDue runs a background update check if enabled, due, and not blocked by battery policy.
func (u *Updater) lookIfDue(ctx context.Context) {
	if ctx.Err() != nil || !u.config.GetBool(updatesconfig.Check) {
		return
	}
	if o, ok := u.Offered(); ok {
		wait := u.config.GetDuration(updatesconfig.CheckEvery)
		if o.Failure != "" {
			wait = min(wait, failedLookWait)
		}
		if time.Since(o.Checked) < wait {
			return
		}
	}
	// Skip check on battery when download deferral is enabled.
	if power.Held(u.config, power.Downloads, "Checking for icebath updates") {
		return
	}
	release, free, err := fsx.TryLock(filepath.Join(shared(install.ID()), "check.lock"))
	if err != nil || !free {
		return
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	u.Check(ctx)
}
