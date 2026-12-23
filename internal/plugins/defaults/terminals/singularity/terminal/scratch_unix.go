//go:build !windows

package terminal

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/rs/zerolog/log"
	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

func sharedScratchCandidate(cfg *config.Config) string {
	name := ""
	if current, err := user.Current(); err == nil {
		name = strings.TrimSpace(current.Username)
	}
	if name == "" {
		if envUser, ok := cfg.LookupEnv("USER"); ok {
			name = strings.TrimSpace(envUser)
		}
	}
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\\x00") {
		return ""
	}
	return filepath.Join("/scratch", name, "icebath-agent")
}

// sharedScratchDir returns /scratch/<user>/icebath-agent on a cluster scratch volume when the user owns or can create it safely.
func sharedScratchDir(cfg *config.Config) (string, bool) {
	candidate := sharedScratchCandidate(cfg)
	if candidate == "" {
		return "", false
	}
	root := filepath.Dir(filepath.Dir(candidate))
	st, err := os.Lstat(root)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return "", false
	}
	switch usable, refused := sharedScratch(candidate); {
	case refused:
		log.Warn().Str("path", candidate).Msg("Refusing /scratch directory with unsafe ownership or permissions, falling back to private sandbox folder")
		return "", false
	case !usable:
		return "", false
	}
	log.Info().Msgf("Using /scratch for sandboxes: %s", candidate)
	return candidate, true
}

// sharedScratch prepares candidate inside the user's directory on a shared scratch volume and reports whether it is usable.
// Cluster admins typically pre-create per-user folders on root-owned scratch volumes, so an existing user folder is accepted
// even if the volume root is not writable. refused is true only when candidate or its parent exists (or is creatable) with
// unsafe ownership or permissions (ensureOwnedDir). Missing user folders on unwritable volumes return (false, false).
func sharedScratch(candidate string) (usable, refused bool) {
	mine := filepath.Dir(candidate)
	if _, err := os.Lstat(mine); err != nil && !terminal.Writable(filepath.Dir(mine)) {
		return false, false
	}
	if !prepareSharedScratch(candidate) {
		return false, true
	}
	return true, false
}

// prepareSharedScratch makes path, the folder for sandboxes, and the folder above it where they are missing, and reports whether
// both are safe to use.
func prepareSharedScratch(path string) bool {
	// The parent can hold unrelated projects. Only change permissions on our own directory.
	return ensureOwnedDir(filepath.Dir(path), false) && ensureOwnedDir(path, true)
}

// ensureOwnedDir creates path if missing and verifies it is a real directory (not a symlink) owned by the current user.
// When leaf is true (the icebath sandbox directory), permissions are tightened to 0700. When leaf is false (the parent user
// scratch folder), existing read permissions are preserved as long as group and world write bits are unset.
func ensureOwnedDir(path string, leaf bool) bool {
	if err := os.Mkdir(path, 0o700); err != nil && !os.IsExist(err) {
		return false
	}
	st, err := os.Lstat(path)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	uid := uint32(os.Getuid())
	if !ok || sys.Uid != uid {
		return false
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	var fst unix.Stat_t
	if err := unix.Fstat(fd, &fst); err != nil || uint32(fst.Uid) != uid {
		return false
	}
	if !leaf {
		return fst.Mode&0o022 == 0
	}
	if fst.Mode&0o777 != 0o700 {
		if err := unix.Fchmod(fd, 0o700); err != nil {
			return false
		}
		if err := unix.Fstat(fd, &fst); err != nil || uint32(fst.Uid) != uid || fst.Mode&0o077 != 0 {
			return false
		}
	}
	return true
}

// verifiedScratchDir reports whether path, the folder for sandboxes on a shared scratch volume, and the folder above it are there
// and safe by the rules ensureOwnedDir prepares them by, without making or changing anything.
func verifiedScratchDir(path string) bool {
	uid := uint32(os.Getuid())
	for _, dir := range []struct {
		path string
		// open is the permission bits nobody but the owner may hold on the folder.
		open os.FileMode
	}{{filepath.Dir(path), 0o022}, {path, 0o077}} {
		st, err := os.Lstat(dir.path)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() || st.Mode().Perm()&dir.open != 0 {
			return false
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || sys.Uid != uid {
			return false
		}
	}
	return true
}
