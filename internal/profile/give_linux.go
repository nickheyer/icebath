//go:build linux

package profile

// Gives the folder and everything below it that is not the owner's to the ids, -1 leaving an id: through descriptors opened without
// following a link, never into another file system or a mount point, a file with more names than one that is not the owner's left, as it
// may be another name of a file outside the folder. How many entries changed hands, and what was left, a line a person reads
func give(dir string, uid, gid int) (int, string, error) {
	h, err := hand(dir, uid, gid, -1, -1, 0)
	if err != nil {
		return 0, "", err
	}
	return h.changed, h.leftover(), nil
}
