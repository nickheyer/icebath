package update

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// recover completes or reverts any interrupted update swap, marks unfinished receipts, and cleans leftover binaries.
func (u *Updater) recover(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	id := install.ID()
	release, other, err := lockUpdate(id, holder{PID: os.Getpid(), Doing: "recovering an earlier update", Since: time.Now()})
	if err != nil || other != nil {
		return
	}
	defer release()
	u.settle(id, install.Current())
}

// settle finishes swap recovery and cleanup under the update lock.
func (u *Updater) settle(id string, in install.Install) {
	said, err := settleSwap(id)
	marked := u.interrupted(id)
	for _, r := range marked {
		if said != "" {
			u.amend(r.ID, func(r *Receipt) { r.step("recovery", true, said) })
		}
		u.note(r.ID, "Update interrupted: "+r.Reason)
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to recover incomplete binary swap")
		u.note("recovery", err.Error())
	} else if said != "" && len(marked) == 0 {
		u.note("recovery", said)
	}
	if in.Program == "" {
		return
	}
	for _, path := range install.Sweep(in.Program) {
		u.note("recovery", "Removed old backup binary "+path+".")
	}
	if staged := install.Staged(in.Program); exists(staged) {
		os.Remove(staged)
	}
}

// Interrupted reports whether an incomplete swap journal or unclosed update receipt exists.
func (u *Updater) Interrupted() (string, bool) {
	id := install.ID()
	// Active swap journal belongs to a running update, not an interrupted one.
	if _, going := running(id); going {
		return "", false
	}
	if exists(journalPath(id)) {
		return "An update binary swap did not complete.", true
	}
	for _, r := range readReceipts(u.receipts(), id) {
		if r.Outcome == Going {
			return "Update " + r.ID + " started at " + r.Started.Format(time.DateTime) + " and exited before completion.", true
		}
	}
	return "", false
}

// Recover immediately completes or reverts an interrupted update, returning a summary.
func (u *Updater) Recover() (string, error) {
	id := install.ID()
	release, other, err := lockUpdate(id, holder{PID: os.Getpid(), Doing: "recovering an earlier update", Since: time.Now()})
	if err != nil {
		return "", err
	}
	if other != nil {
		return "", &refused{Code: "running", Words: "Another update is already running: " + other.said()}
	}
	defer release()
	said, err := settleSwap(id)
	if err != nil {
		return "", err
	}
	marked := u.interrupted(id)
	switch {
	case said != "":
		return said, nil
	case len(marked) > 0:
		return "Marked " + strs.Count(len(marked), "unfinished update") + " as interrupted.", nil
	}
	return "No interrupted updates found.", nil
}
