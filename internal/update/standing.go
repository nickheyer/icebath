package update

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/install"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// How the updates of the install stand, as the Update page, the status and the doctor read them
type Standing struct {
	Build   install.Build
	Install install.Install
	// Id of the install, as its channel record and its shared folder name it
	ID string
	// Channel it follows, whether a person chose it, and where it was chosen
	Channel string
	Chosen  bool
	From    string
	Route   string
	// Why the install does not update itself, empty when it does
	Refusal string
	// Kind of the refusal
	code string
	// What the last look found, false when it never looked
	Offer   Offer
	Offered bool
	// The update going on now in this process or another, as it says itself; empty when none
	Going string
	// The last update, nil when none is kept
	Last *Receipt
	// Steps the last update still owes, and why each failed last or waits for the computer to be plugged in
	Owed     []string
	Failures map[string]string
	// What an update left part way, empty when nothing
	Interrupted string
	// How a release is checked
	Checked string
	// The look for new versions is on
	Looking bool
}

// How the updates of the install stand now, read from disk without looking anything up
func (u *Updater) Standing() Standing {
	in := install.Current()
	s := Standing{Build: install.Running(), Install: in, ID: install.ID(), Route: route(in), Checked: install.Checked(),
		Looking: u.config.GetBool(updatesconfig.Check)}
	if refused := refusal(in, u.config); refused != nil {
		s.Refusal, s.code = refused.Words, refused.Code
	}
	if follow, err := u.following(in, ""); err == nil {
		s.Channel, s.Chosen, s.From = follow.Channel, follow.Chosen, follow.From
	}
	s.Offer, s.Offered = u.Offered()
	if current, ok := u.Current(); ok {
		s.Going = "This icebath is updating (" + current.ID + ")."
	} else if h, ok := running(s.ID); ok {
		s.Going = h.said()
	}
	if receipts := readReceipts(u.receipts(), s.ID); len(receipts) > 0 {
		s.Last = &receipts[0]
	}
	s.Owed, s.Failures, _ = u.Owed()
	s.Interrupted, _ = u.Interrupted()
	return s
}

// Whether the install would update itself but can't write the folder of its program
func (s Standing) Unwritable() bool {
	return s.code == codeFolder
}

// What a person may pick to follow: stable and main, then the channels the archive lists; why the archive could not be read, empty when
// it was
func (u *Updater) Channels(ctx context.Context) ([]Channel, string) {
	out := []Channel{
		{Name: Stable, Title: "Stable", About: "The latest release, the newest a person can count on"},
		{Name: Main, Title: "Main", About: "Every build of the main branch, as soon as it is made"},
	}
	r, err := parseRepo(u.repository(install.Current()))
	if err != nil {
		return out, err.Error()
	}
	a, err := newArchive(u.config.GetString(updatesconfig.Archive), r, httpx.Env(u.config.Getenv))
	if err != nil {
		return out, err.Error()
	}
	listed, err := a.index(ctx)
	if err != nil {
		return out, err.Error()
	}
	return append(out, listed...), ""
}

// Updates of the install kept, newest first
func (u *Updater) History() []Receipt {
	return readReceipts(u.receipts(), install.ID())
}

// The update of the id, or the one whose id starts with it; false when none or several
func (u *Updater) Receipt(id string) (Receipt, bool) {
	return readReceipt(u.receipts(), id)
}

// What /version says: the build, how this icebath came here and what the last look for a newer one found, read from disk
func Version() []string {
	b, in := install.Running(), install.Current()
	lines := []string{b.Line()}
	switch {
	case in.Steward != "":
		lines = append(lines, "Installed by "+in.Steward+".")
	case in.Method == install.Checkout:
		lines = append(lines, "Built in the source checkout at "+in.Checkout+".")
	}
	if o, ok := lastOffer(); ok {
		lines = append(lines, o.Said())
	}
	return lines
}
