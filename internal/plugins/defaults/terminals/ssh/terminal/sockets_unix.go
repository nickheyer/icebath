//go:build !windows

package terminal

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
)

// platformSocketDirs returns the private runtime folder when it is a real folder this user owns that nobody else can enter, then
// per-user folders under the system temporary folder and under /tmp, whose short path fits a socket where a deep TMPDIR does not.
func platformSocketDirs() []string {
	user := "icebath-ssh-" + strconv.Itoa(os.Getuid())
	var dirs []string
	if runtime := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(runtime) && private(runtime) == nil {
		dirs = append(dirs, filepath.Join(runtime, "icebath-ssh"))
	}
	return append(dirs, filepath.Join(os.TempDir(), user), filepath.Join("/tmp", user))
}

// ownedPrivate creates dir with mode 0700 when missing and confirms it is a real folder this user owns that nobody else can enter.
// A folder of this user's that others can enter is tightened to 0700.
func ownedPrivate(dir string) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if err := owned(info); err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

// private confirms dir is a real folder this user owns that nobody else can enter, without changing it.
func private(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if err := owned(info); err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s can be entered by other users", dir)
	}
	return nil
}

// owned confirms info describes a real folder, not a symlink, owned by this user.
func owned(info os.FileInfo) error {
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is not a real folder", info.Name())
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() {
		return fmt.Errorf("%s belongs to another user", info.Name())
	}
	return nil
}
