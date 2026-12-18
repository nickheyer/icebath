package update

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// recover completes or reverts any interrupted update swap, marks unfinished receipts, and cleans leftover binaries. When unsettled finds
// none of these, the start neither locks nor writes anything. When it finds any of them, recover takes the update lock, and settle looks
// at all of them again under it.
func (u *Updater) recover(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	id, program := install.ID(), install.Program()
	if !u.unsettled(ctx, id, program) {
		return
	}
	release, other, err := lockUpdate(id, holder{PID: os.Getpid(), Doing: "recovering an earlier update", Since: time.Now()})
	if err != nil || other != nil {
		return
	}
	defer release()
	u.settle(id, program)
}

// unsettled reports whether settle has work for installation id with the binary at program: a swap journal, a receipt still marked as
// running, a staged binary, or a backup binary that Sweep would remove. It reads those facts without the update lock and changes none
// of them. A running update holds the lock for as long as any of these facts belongs to it, so anything this look finds is either left
// over from an update that ended, or belongs to an update that holds the lock, which keeps settle out. The look at the backups holds the
// backups lock instead (install.Sweepable), which every swap, restore and sweep also takes.
func (u *Updater) unsettled(ctx context.Context, id, program string) bool {
	if _, err := os.Stat(journalPath(id)); !errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if slices.ContainsFunc(readReceipts(u.receipts(), id), func(r Receipt) bool { return r.Outcome == Going }) {
		return true
	}
	return program != "" && (exists(install.Staged(program)) || install.Sweepable(ctx, program))
}

// settle finishes swap recovery and cleanup under the update lock. program is the path to this installation's binary, or empty if
// unknown.
func (u *Updater) settle(id, program string) {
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
	if program == "" {
		return
	}
	for _, path := range install.Sweep(program) {
		u.note("recovery", "Removed old backup binary "+path+".")
	}
	if staged := install.Staged(program); exists(staged) {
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
