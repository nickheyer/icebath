//go:build !windows

package server

import (
	"os"
	"syscall"

	"github.com/rs/zerolog/log"
)

// owner returns the owner of path, or of its folder when path does not exist yet, before a rewrite. ok is false when neither can be read.
func owner(path, dir string) (uid, gid int, ok bool) {
	for _, probe := range []string{path, dir} {
		if info, err := os.Stat(probe); err == nil {
			if st, isStat := info.Sys().(*syscall.Stat_t); isStat {
				return int(st.Uid), int(st.Gid), true
			}
		}
	}
	return 0, 0, false
}

// keepOwner hands a rewritten file back to its previous owner when root rewrote it: an atomic replace leaves the file owned by the writer,
// so a command run as root against a store an unprivileged icebath uses would otherwise lock that icebath out of its own jobs.
func keepOwner(path string, uid, gid int, known bool) {
	if !known || os.Geteuid() != 0 || uid == os.Geteuid() && gid == os.Getegid() {
		return
	}
	if err := os.Chown(path, uid, gid); err != nil {
		log.Warn().Str("path", path).Int("uid", uid).Int("gid", gid).Err(err).
			Msg("Could not hand the rewritten job store back to its owner, so an icebath running as that user may no longer write it")
	}
}
