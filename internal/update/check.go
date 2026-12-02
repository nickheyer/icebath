package update

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/power"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Wait before a look that failed is tried again
const failedLookWait = time.Hour

// What the last look for a newer version found
type Offer struct {
	Checked time.Time `json:"checked"`
	// What went wrong when the look failed, empty when it worked
	Failure string `json:"failure,omitempty"`
	// Build that looked, which a look of another build does not stand for
	Build   string `json:"build"`
	Commit  string `json:"commit,omitempty"`
	Channel string `json:"channel,omitempty"`
	// What the channel delivers: its version, tag, commit, when it was published and its page
	Version   string    `json:"version,omitempty"`
	Tag       string    `json:"tag,omitempty"`
	Target    string    `json:"target,omitempty"`
	Published time.Time `json:"published,omitzero"`
	Page      string    `json:"page,omitempty"`
	// An update would put it in place, moving back doing so; commits it has that this build lacks, -1 when not known
	Moves bool `json:"moves"`
	Back  bool `json:"back,omitempty"`
	Ahead int  `json:"ahead"`
	// Why this build stays, and the words of what updates an install that does not update itself
	Waits    string `json:"waits,omitempty"`
	Updating string `json:"updating,omitempty"`
}

// Whether there is something newer for the install to take
func (o Offer) Newer() bool {
	return o.Failure == "" && o.Version != "" && o.Moves && !o.Back
}

// What the offer says, a sentence or two a person reads
func (o Offer) Said() string {
	switch {
	case o.Failure != "":
		return "The last look for a newer version failed: " + o.Failure
	case o.Version == "" && o.Updating != "":
		return o.Updating
	case o.Version == "":
		return "icebath has not looked for a newer version yet."
	case o.Updating != "" && o.Moves:
		return "icebath " + o.Version + " is out. " + o.Updating
	case o.Moves && o.Back:
		return "The " + o.Channel + " channel delivers " + o.Version + ", older than this build: /update moves back to it."
	case o.Moves:
		return "icebath " + o.Version + " is out. /update installs it."
	case o.Waits != "":
		return o.Waits
	}
	return "This is the newest version of " + o.Channel + "."
}

// File of the last look of the install, shared by every icebath of the install
func offerPath(id string) string {
	return filepath.Join(shared(id), "check.json")
}

// What the last look of this build found, false when it never looked or another build did
func (u *Updater) Offered() (Offer, bool) {
	return lastOffer()
}

// What the last look of this build found, read from the folder the install's processes share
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

// Looks for a newer version of the install's channel now, keeping what it found for the windows and the next looks; an install that does
// not update itself looks for the newest stable release and says what updates it
func (u *Updater) Check(ctx context.Context) (Offer, error) {
	in, b := install.Current(), install.Running()
	o := Offer{Checked: time.Now(), Build: b.Version, Commit: b.Commit, Ahead: -1}
	var err error
	if refused := refusal(in, u.config); refused != nil && refused.Code != codeFolder {
		err = u.checkRefused(ctx, in, b, refused, &o)
	} else {
		var p *Plan
		if p, err = u.Plan(ctx, Options{}); err == nil {
			o.Channel, o.Version, o.Tag, o.Target, o.Published, o.Page = p.Channel, p.Target.Version, p.Target.Tag, p.Target.Commit,
				p.Target.Published, p.Target.Page
			o.Moves, o.Back, o.Ahead, o.Waits = p.Moves, p.Back, p.Ahead, p.Waits
			if refused != nil {
				o.Updating = refused.Words
			}
		}
	}
	if err != nil {
		o.Failure = err.Error()
	}
	before, had := u.Offered()
	if data, merr := json.Marshal(o); merr == nil {
		fsx.Write(offerPath(install.ID()), data, 0o600)
	}
	if o.Newer() && (!had || before.Version != o.Version) {
		u.emit(Event{Kind: Offered, Text: o.Said(), Version: o.Version})
	}
	return o, err
}

// The look of an install a package manager, an image or a pinned build keeps: the newest stable release against this build's version
func (u *Updater) checkRefused(ctx context.Context, in install.Install, b install.Build, refused *refused, o *Offer) error {
	if refused.Code != codeSteward || in.Method == install.Pinned {
		o.Updating = refused.Words
		return nil
	}
	r, err := parseRepo(u.repository(in))
	if err != nil {
		return err
	}
	latest, err := newGithub(r, httpx.Env(u.config.Getenv)).latest(ctx)
	if err != nil {
		return err
	}
	o.Channel, o.Version, o.Tag, o.Target, o.Published, o.Page = Stable, latest.version(), latest.Tag, latest.Commit, latest.Published, latest.Page
	o.Moves, o.Updating = install.Compare(latest.Tag, b.Version) > 0, refused.Words
	return nil
}

// Looks for a newer version when the settings let it and the last look is old enough: a day or what the settings say after one that
// worked, an hour after one that failed; one process of the install looks at a time, the others reading what it found; none while On
// battery holds downloads
func (u *Updater) lookIfDue(ctx context.Context) {
	if !u.config.GetBool(updatesconfig.Check) {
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
	// The look fetches the releases of the channel, so it waits for the wall as On battery says of downloads
	if power.Held(u.config, power.Downloads, "The look for a new version of icebath") {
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
