package checkpoints

import (
	"github.com/lotekrelay/icebath/v2/internal/checkpoints"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// registrant cleans up and rekeys checkpoint data when a profile is deleted or renamed.
type registrant struct {
	config *config.Config
}

func registerProfile(registry *profile.Registry, cfg *config.Config) {
	registry.Register(registrant{config: cfg})
}

// Delete is a no-op because checkpoints reside inside the profile directory.
func (registrant) Delete(string) error {
	return nil
}

// Move rekeys checkpoint paths from old to renamed and summarizes any failures.
func (r registrant) Move(old, renamed string) ([]string, error) {
	migrated, err := checkpoints.Open(r.config.In(renamed)).Rekey(r.config.ProfileDir(old), r.config.ProfileDir(renamed))
	var lines []string
	if migrated > 0 {
		lines = append(lines, "Moved checkpoints for "+strs.Count(migrated, "project")+" to the new profile name.")
	}
	if err == nil {
		return lines, nil
	}
	failed := 1
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		failed = len(joined.Unwrap())
	}
	return lines, profile.Worded("Could not move checkpoints for " + strs.Count(failed, "project") + " to the new profile name.")
}
