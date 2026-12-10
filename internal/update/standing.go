package update

import (
	"context"

	"github.com/nickheyer/icebath/v2/internal/install"
	updatesconfig "github.com/nickheyer/icebath/v2/internal/update/config"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Standing summarizes the current update status, channel, and pending tasks for an installation.
type Standing struct {
	Build   install.Build
	Install install.Install
	// Installation ID used for channel records and shared cache paths.
	ID string
	// Channel configuration and selection source.
	Channel string
	Chosen  bool
	From    string
	Route   string
	// Refusal explains why self-update is blocked, if applicable.
	Refusal string
	// Internal refusal code.
	code string
	// Cached update check result.
	Offer   Offer
	Offered bool
	// Active update description, if any.
	Going string
	// Most recent update receipt, if available.
	Last *Receipt
	// Pending post-update tasks and their failure or hold reasons.
	Owed     []string
	Failures map[string]string
	// Description of any interrupted update awaiting recovery.
	Interrupted string
	// Verification method used for updates.
	Checked string
	// Looking is true when background update checks are enabled.
	Looking bool
}

// Standing loads the current update state from disk without making network requests.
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
		s.Going = "Update in progress (" + current.ID + ")."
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

// Unwritable reports whether self-update is blocked only by program directory permissions.
func (s Standing) Unwritable() bool {
	return s.code == codeFolder
}

// Channels returns available update channels, including stable, main, and custom archive channels.
func (u *Updater) Channels(ctx context.Context) ([]Channel, string) {
	out := []Channel{
		{Name: Stable, Title: "Stable", About: "The latest stable release"},
		{Name: Main, Title: "Main", About: "Latest build from the main branch"},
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

// History returns retained update receipts for this installation, newest first.
func (u *Updater) History() []Receipt {
	return readReceipts(u.receipts(), install.ID())
}

// Receipt finds a receipt by exact ID or unique prefix.
func (u *Updater) Receipt(id string) (Receipt, bool) {
	return readReceipt(u.receipts(), id)
}

// Version returns the running build, installation source, and cached update check summary.
func Version() []string {
	b, in := install.Running(), install.Current()
	lines := []string{b.Line()}
	switch {
	case in.Steward != "":
		lines = append(lines, "Installed by "+in.Steward+".")
	case in.Method == install.Checkout:
		lines = append(lines, "Built from source checkout "+in.Checkout+".")
	}
	if o, ok := lastOffer(); ok {
		lines = append(lines, o.Said())
	}
	return lines
}
