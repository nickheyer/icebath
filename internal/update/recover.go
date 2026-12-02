package update

import (
	"context"
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Settles what an earlier update of the install left part way when no update runs now: a swap a kill cut short, receipts of updates that
// ended with no word, programs moved aside that nothing runs any more
func (u *Updater) recover(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	id := install.ID()
	release, other, err := lockUpdate(id, holder{PID: os.Getpid(), Doing: "settling what an earlier update left", Since: time.Now()})
	if err != nil || other != nil {
		return
	}
	defer release()
	u.settle(id, install.Current())
}

// Settles what an earlier update left, the lock of the install's updates held
func (u *Updater) settle(id string, in install.Install) {
	said, err := settleSwap(id)
	marked := u.interrupted(id)
	for _, r := range marked {
		if said != "" {
			u.amend(r.ID, func(r *Receipt) { r.step("recovery", true, said) })
		}
		u.note(r.ID, "The update was interrupted: "+r.Reason)
	}
	if err != nil {
		log.Warn().Err(err).Msg("A swap of the program an update left part way could not be settled")
		u.note("recovery", err.Error())
	} else if said != "" && len(marked) == 0 {
		u.note("recovery", said)
	}
	if in.Program == "" {
		return
	}
	for _, path := range install.Sweep(in.Program) {
		u.note("recovery", "Removed "+path+", a program an update moved aside that nothing runs any more.")
	}
	if staged := install.Staged(in.Program); exists(staged) {
		os.Remove(staged)
	}
}

// Whether something an update left part way waits to be settled: a swap journal, or a receipt of an update under way that nothing runs
func (u *Updater) Interrupted() (string, bool) {
	id := install.ID()
	// The journal of a swap an update going on in another process makes now is no swap left part way
	if _, going := running(id); going {
		return "", false
	}
	if exists(journalPath(id)) {
		return "A swap of the program an update began did not finish.", true
	}
	for _, r := range readReceipts(u.receipts(), id) {
		if r.Outcome == Going {
			return "The update " + r.ID + " began " + r.Started.Format(time.DateTime) + " and its process ended part way.", true
		}
	}
	return "", false
}

// Settles now what an earlier update left part way, as the doctor's repair asks; what it did, in a sentence
func (u *Updater) Recover() (string, error) {
	id := install.ID()
	release, other, err := lockUpdate(id, holder{PID: os.Getpid(), Doing: "settling what an earlier update left", Since: time.Now()})
	if err != nil {
		return "", err
	}
	if other != nil {
		return "", &refused{Code: "running", Words: "An update is going on: " + other.said()}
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
		return "Marked the receipts of " + strs.Count(len(marked), "update") + " that ended part way as interrupted.", nil
	}
	return "Nothing an update left was waiting.", nil
}
