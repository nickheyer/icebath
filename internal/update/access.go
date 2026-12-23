package update

import (
	"errors"
	"strconv"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// giveBack restores user ownership of the settings directory after an elevated Windows update and records any failures for doctor repair.
func (r *run) giveBack() {
	if !fsx.Elevated() {
		return
	}
	dir := r.u.config.Dir()
	done, err := fsx.RepairTree(dir)
	switch {
	case err != nil && !errors.Is(err, fsx.ErrNotElevated):
		r.step("access", false, "Files created in "+dir+" during the elevated run could not be reassigned to your user: "+err.Error())
		r.edit(func(rec *Receipt) {
			rec.owe("access", err.Error(), "Run /doctor profile.access to repair it.")
		})
		return
	case len(done.Failed) > 0:
		r.step("access", false, strs.Capital(strs.Count(done.Granted, "entry"))+" in "+dir+" reassigned to your user, and "+
			strconv.Itoa(len(done.Failed))+" failed (for example "+done.Failed[0].Path+": "+done.Failed[0].Why+")")
		r.edit(func(rec *Receipt) {
			rec.owe("access", done.Failed[0].Path+": "+done.Failed[0].Why, "Run /doctor profile.access to repair it.")
		})
		return
	}
	said := "All entries in " + dir + " are owned by your user after the elevated run"
	if done.Granted > 0 {
		said += ", with " + strs.Count(done.Granted, "entry") + " reassigned"
	}
	if len(done.Skips) > 0 {
		said += " and " + strs.Count(len(done.Skips), "link") + " skipped"
	}
	r.step("access", true, said+".")
}
