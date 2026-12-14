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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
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

func sharedScratchDir(cfg *config.Config) (string, bool) {
	st, err := os.Lstat("/scratch")
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() || !terminal.Writable("/scratch") {
		return "", false
	}
	candidate := sharedScratchCandidate(cfg)
	if candidate == "" {
		return "", false
	}
	parent := filepath.Dir(candidate)
	if !ensurePrivateOwnedDir(parent) || !ensurePrivateOwnedDir(candidate) {
		log.Warn().Str("path", candidate).Msg("Refusing /scratch directory with unsafe ownership or permissions, falling back to private sandbox folder")
		return "", false
	}
	log.Info().Msgf("Using /scratch for sandboxes: %s", candidate)
	return candidate, true
}

func ensurePrivateOwnedDir(path string) bool {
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

func verifiedScratchDir(path string) bool {
	uid := uint32(os.Getuid())
	for _, dir := range []string{filepath.Dir(path), path} {
		st, err := os.Lstat(dir)
		if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() || st.Mode().Perm()&0o077 != 0 {
			return false
		}
		sys, ok := st.Sys().(*syscall.Stat_t)
		if !ok || sys.Uid != uid {
			return false
		}
	}
	return true
}
