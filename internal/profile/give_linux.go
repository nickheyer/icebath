//go:build linux

package profile

import "github.com/lotekrelay/icebath/v2/internal/launch"

// give recursively updates ownership of dir entries not already owned by uid/gid without crossing symlinks, mount points, or foreign hardlinks.
func give(dir string, uid, gid int, lease *launch.Startup) (int, string, error) {
	h, err := hand(dir, uid, gid, -1, -1, 0, ownerPhase, lease)
	if err != nil {
		return 0, "", err
	}
	return h.changed, h.leftover(), nil
}
