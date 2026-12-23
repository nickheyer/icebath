package profile

import (
	"fmt"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// joints retargets directory junctions inside a renamed profile folder to match the new path.
// Because Windows junctions store absolute paths, fallback junctions created during restores or
// manual junctions pointing inside the profile would otherwise point at the old profile path.
type joints struct {
	config *config.Config
}

// rejoined updates junctions inside dir after a directory tree staged at was is renamed into place.
func rejoined(dir, was string) {
	if _, err := fsx.Rejoin(dir, was); err != nil {
		log.Warn().Err(err).Str("folder", dir).Msg("Failed to update some junctions after renaming the folder. They may be broken until " +
			"the profile is renamed again or the links are recreated")
	}
}

// Delete does nothing because deleting a profile removes its directory along with any junctions inside it.
func (joints) Delete(string) error {
	return nil
}

// Move updates junctions inside the renamed profile directory from old to renamed.
// Junctions already pointing to the right location are skipped, making retries idempotent.
func (j joints) Move(old, renamed string) ([]string, error) {
	changed, err := fsx.Rejoin(j.config.ProfileDir(renamed), j.config.ProfileDir(old))
	var lines []string
	if changed > 0 {
		lines = append(lines, fmt.Sprintf("Updated %s inside the profile to point to %s.", strs.Count(changed, "junction"), renamed))
	}
	if left := failures(err); len(left) > 0 {
		return lines, Worded(fmt.Sprintf("Could not update some junctions inside %s for the renamed folder. They may still point to %s: %s.",
			renamed, old, failure(left[0])))
	}
	return lines, nil
}
