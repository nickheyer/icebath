package update

import (
	"errors"
	"strconv"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Gives the user back the settings folder an update run as administrator on Windows left to the administrators: every entry of its tree
// the user lacks full control of, inherited by what comes to be in a folder, never through a link or a junction; nothing for an update
// that is not elevated. What it did, or what it could not, is a step of the receipt, and what it left is owed to the doctor's repair
func (r *run) giveBack() {
	if !fsx.Elevated() {
		return
	}
	dir := r.u.config.Dir()
	done, err := fsx.RepairTree(dir)
	switch {
	case err != nil && !errors.Is(err, fsx.ErrNotElevated):
		r.step("access", false, "What this run as administrator made in "+dir+" was not given back to your user: "+err.Error())
		r.receipt.owe("access", err.Error(), "/doctor profile.access repairs it.")
		return
	case len(done.Failed) > 0:
		r.step("access", false, strs.Capital(strs.Count(done.Granted, "entry"))+" of "+dir+" given back to your user, "+
			strconv.Itoa(len(done.Failed))+" not, such as "+done.Failed[0].Path+": "+done.Failed[0].Why)
		r.receipt.owe("access", done.Failed[0].Path+": "+done.Failed[0].Why, "/doctor profile.access repairs it.")
		return
	}
	said := "Every entry of " + dir + " is your user's to use after this run as administrator"
	if done.Granted > 0 {
		said += ", " + strs.Count(done.Granted, "entry") + " given back"
	}
	if len(done.Skips) > 0 {
		said += "; " + strs.Count(len(done.Skips), "link") + " left as they are"
	}
	r.step("access", true, said+".")
}
