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

	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The folder only the account may use while it runs, its XDG_RUNTIME_DIR: the container's, otherwise the one a sign-in of the account gets,
// /run/user/<uid>. A process started as root makes it, hands it with what is in it to the account and keeps it to the account alone; one
// started as the account makes it itself. A folder that is a link, or another user's, is never used: the next is tried, and with none
// left the variable is unset rather than naming a folder someone else holds. Called before this process becomes the account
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
			b.problem("runtime:"+path, "The runtime folder "+path+" is not used. "+strs.Full(err.Error()))
			continue
		}
		os.Setenv("XDG_RUNTIME_DIR", path)
		return path
	}
	os.Unsetenv("XDG_RUNTIME_DIR")
	return ""
}

// Makes the runtime folder at the path the account's alone, 0700: its parent opened from the root of the system without a link and as one
// only root or this user can change, made as root where it is missing. The folder made there, or the one there taken when it is no link and
// belongs to root or the account, and as root handed to the account with everything in it
func makeRuntime(path string, uid, gid, beforeUID, beforeGID int, root bool) error {
	if !filepath.IsAbs(path) {
		return errors.New("it is not an absolute path")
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
	// A link, a file in its place, or one removed since it was made, is refused in the words openFolder gives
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
			return errors.New("of what is in it, " + left)
		}
	}
	return unix.Fchmod(fd, 0o700)
}

// Why a runtime folder of this owner can't be the account's: one of a user who is neither root nor the account is refused, and one of root
// as well where the account makes it itself, since only root hands it over
func runtimeOwner(st *unix.Stat_t, uid int, root bool) error {
	switch {
	case int(st.Uid) == uid, st.Uid == 0 && root:
		return nil
	case st.Uid == 0:
		return errors.New("it belongs to root, and only a root start can give it to the account")
	}
	return fmt.Errorf("it belongs to the user %d, who is neither root nor the account", st.Uid)
}
