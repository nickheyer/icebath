package diskcleanup

import (
	"context"
	"errors"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/hooks/diskcleanup/cleanup"
	"github.com/lotekrelay/icebath/v2/internal/profile"
)

type profileHost struct {
	cleanup *cleanup.Cleanup
}

func registerProfile(registry *profile.Registry, tidy *cleanup.Cleanup) {
	// No sweep starts for a profile while its folder is being moved or deleted.
	tidy.Moving(registry.Halted)
	registry.Register(profileHost{cleanup: tidy})
}

// Stop cancels the profile's sweep, waits for it to record deletions, and closes open audit logs before the profile folder changes.
// If a sweep fails to stop in time, Holds reports it to block the move.
func (p profileHost) Stop(name string) error {
	return errors.Join(p.cleanup.Halt(name), p.cleanup.CloseLogs(name))
}

// Holds reports a sweep still running for the profile.
func (p profileHost) Holds(name string) string {
	if p.cleanup.Busy(name) {
		return "Disk cleanup is deleting files for this profile. Wait for it to finish."
	}
	return ""
}

// Freeze holds back every write to a cleanup folder while profile folders are moved or deleted.
func (p profileHost) Freeze([]string) (release func()) {
	return p.cleanup.Freeze()
}

func (p profileHost) Delete(name string) error {
	return p.cleanup.Evict(name)
}

func (p profileHost) Move(old, renamed string) ([]string, error) {
	return p.cleanup.Rename(context.Background(), old, renamed)
}
