//go:build linux

package profile

import "github.com/nickheyer/icebath/v2/internal/launch"

// Gives the folder and everything below it that is not the owner's to the ids, -1 leaving an id: through descriptors opened without
// following a link, never into another file system or a mount point, a file with more names than one that is not the owner's left, as it
// may be another name of a file outside the folder. The walk holds a progress lease on the startup watchdog given, nil for none. How many
// entries changed hands, and what was left, a line a user reads
func give(dir string, uid, gid int, lease *launch.Startup) (int, string, error) {
	h, err := hand(dir, uid, gid, -1, -1, 0, ownerPhase, lease)
	if err != nil {
		return 0, "", err
	}
	return h.changed, h.leftover(), nil
}
