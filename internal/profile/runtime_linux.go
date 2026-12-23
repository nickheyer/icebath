//go:build linux

package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// runtime ensures a private (0700) XDG_RUNTIME_DIR for the image account (trying $XDG_RUNTIME_DIR then /run/user/<uid>),
// unsetting XDG_RUNTIME_DIR if no safe directory can be prepared. Must be called before dropping privileges.
func (b *Boot) runtime() string {
	root := os.Geteuid() == 0
	var candidates []string
	if given := strings.TrimSpace(os.Getenv("XDG_RUNTIME_DIR")); given != "" {
		candidates = append(candidates, given)
	}
	if login := "/run/user/" + strconv.Itoa(b.Account.UID); !slices.Contains(candidates, login) {
		candidates = append(candidates, login)
	}
	for _, path := range candidates {
		if err := makeRuntime(path, b.Account.UID, b.Account.GID, b.before.UID, b.before.GID, root); err != nil {
			b.problem("runtime:"+path, "Skipping runtime directory "+path+": "+strs.Full(err.Error()))
			continue
		}
		os.Setenv("XDG_RUNTIME_DIR", path)
		return path
	}
	os.Unsetenv("XDG_RUNTIME_DIR")
	return ""
}

// makeRuntime creates or validates path with 0700 permissions without following symlinks, transferring ownership when root is true.
func makeRuntime(path string, uid, gid, beforeUID, beforeGID int, root bool) error {
	if !filepath.IsAbs(path) {
		return errors.New("not an absolute path")
	}
	made := uint32(0)
	if root {
		made = 0o755
	}
	parent, err := openPath(filepath.Dir(path), made, true)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	name := filepath.Base(path)
	if err := unix.Mkdirat(parent, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
		return err
	}
	// Reject symlinks, regular files, or entries removed concurrently.
	fd, err := openFolder(parent, name)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if err := runtimeOwner(&st, uid, root); err != nil {
		return err
	}
	if root {
		h := &handing{uid: uid, gid: gid, beforeUID: beforeUID, beforeGID: beforeGID, dev: st.Dev, mounts: mounted(filepath.Clean(path))}
		h.change(fd, &st, path)
		h.folder(fd, filepath.Clean(path))
		if left := h.leftover(); left != "" {
			return errors.New("incomplete ownership transfer: " + left)
		}
	}
	return unix.Fchmod(fd, 0o700)
}

// runtimeOwner verifies st is owned by uid (or root when root is true).
func runtimeOwner(st *unix.Stat_t, uid int, root bool) error {
	switch {
	case int(st.Uid) == uid, st.Uid == 0 && root:
		return nil
	case st.Uid == 0:
		return errors.New("owned by root, and only a root startup can transfer it to the account")
	}
	return fmt.Errorf("owned by UID %d instead of root or the account", st.Uid)
}
