//go:build linux

package profile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lotekrelay/icebath/v2/internal/launch"
)

// handing: tracks an fd-based ownership traversal that avoids symlink races and cross-mount changes.
type handing struct {
	// Target UID and GID to assign.
	uid, gid int
	// Previous account UID/GID before remapping (-1 if unchanged).
	beforeUID, beforeGID int
	// Root device ID and child mount points to skip.
	dev    uint64
	mounts map[string]bool
	// Count of updated entries and descriptions of skipped/failed entries.
	changed int
	left    []string
	// Startup watchdog lease renewed periodically during traversal (may be nil).
	lease   *launch.Startup
	phase   string
	visited int
}

// openPath traverses path from "/" without following symlinks and ensures ancestor directories are owned by root or the current user.
func openPath(path string, made uint32, whole bool) (int, error) {
	return openTrusting(path, made, whole, -1)
}

// openTrusting traverses path from "/" without following symlinks, also trusting ancestor directories owned by owner (when >= 0).
func openTrusting(path string, made uint32, whole bool, owner int) (int, error) {
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) {
		return -1, fmt.Errorf("%s is not an absolute path.", path)
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
	if path == "/" {
		parts = nil
	}
	at := "/"
	for i, part := range parts {
		last := i == len(parts)-1
		if err := trusted(fd, at, owner); err != nil {
			unix.Close(fd)
			return -1, err
		}
		mode := uint32(0o755)
		if last {
			mode = made
		}
		next, err := openFolder(fd, part)
		if errors.Is(err, errGone) && made != 0 {
			if err := unix.Mkdirat(fd, part, mode); err != nil && !errors.Is(err, unix.EEXIST) {
				unix.Close(fd)
				return -1, err
			}
			next, err = openFolder(fd, part)
		}
		unix.Close(fd)
		at = filepath.Join(at, part)
		switch {
		case errors.Is(err, errLink):
			return -1, fmt.Errorf("%s traverses symlink %s, which icebath will not follow. Use the real directory path.", path, at)
		case errors.Is(err, errNoFolder):
			return -1, fmt.Errorf("%s is not a directory.", at)
		case errors.Is(err, errGone):
			return -1, fmt.Errorf("%s does not exist.", at)
		case err != nil:
			return -1, err
		}
		fd = next
	}
	if whole {
		if err := trusted(fd, at, owner); err != nil {
			unix.Close(fd)
			return -1, err
		}
	}
	return fd, nil
}

var (
	errLink     = errors.New("it is a symlink, which icebath will not follow")
	errNoFolder = errors.New("it is not a directory")
	errGone     = errors.New("it does not exist")
)

// openFolder opens name inside dir with O_DIRECTORY|O_NOFOLLOW, mapping Linux ENOTDIR/ELOOP to errLink, errNoFolder, or errGone.
func openFolder(dir int, name string) (int, error) {
	fd, err := unix.Openat(dir, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	switch {
	case err == nil:
		return fd, nil
	case errors.Is(err, unix.ENOENT):
		return -1, errGone
	case !errors.Is(err, unix.ENOTDIR) && !errors.Is(err, unix.ELOOP):
		return -1, err
	}
	var st unix.Stat_t
	switch err := unix.Fstatat(dir, name, &st, unix.AT_SYMLINK_NOFOLLOW); {
	case errors.Is(err, unix.ENOENT):
		return -1, errGone
	case err != nil:
		return -1, err
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return -1, errLink
	}
	return -1, errNoFolder
}

// trusted verifies fd is owned by root, the current EUID, or owner, and is not writable by others without the sticky bit.
func trusted(fd int, path string, owner int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != 0 && int(st.Uid) != os.Geteuid() && (owner < 0 || int(st.Uid) != owner) {
		return fmt.Errorf("%s is owned by UID %d, who could swap entries inside it.", path, st.Uid)
	}
	if st.Mode&0o022 != 0 && st.Mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("%s is writable by group or others without the sticky bit, so entries could be swapped.", path)
	}
	return nil
}

// hand traverses path using open descriptors, assigning uid/gid without crossing symlinks or mount points.
func hand(path string, uid, gid, beforeUID, beforeGID int, made uint32, phase string, lease *launch.Startup) (*handing, error) {
	fd, err := openTrusting(path, made, false, uid)
	if err != nil {
		return nil, err
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return nil, err
	}
	h := &handing{uid: uid, gid: gid, beforeUID: beforeUID, beforeGID: beforeGID, dev: st.Dev, mounts: mounted(filepath.Clean(path)),
		lease: lease, phase: phase}
	lease.Lease(handLease, phase)
	h.change(fd, &st, path)
	h.folder(fd, filepath.Clean(path))
	return h, nil
}

// visit increments the visited counter and renews the watchdog lease every handRenew entries.
func (h *handing) visit() {
	h.visited++
	if h.visited%handRenew == 0 {
		h.lease.Lease(handLease, h.phase)
	}
}

// mounted returns all mount points beneath path from /proc/self/mountinfo.
func mounted(path string) map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return out
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		if point := unescape(fields[4]); strings.HasPrefix(point, path+"/") {
			out[point] = true
		}
	}
	return out
}

// unescape decodes octal escape sequences (\NNN) used in /proc/self/mountinfo paths.
func unescape(field string) string {
	var b strings.Builder
	for i := 0; i < len(field); i++ {
		if field[i] == '\\' && i+3 < len(field) {
			if n, err := strconv.ParseUint(field[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(field[i])
	}
	return b.String()
}

// folder updates ownership of entries in fd and recurses into child directories.
func (h *handing) folder(fd int, path string) {
	dup, err := unix.Dup(fd)
	if err != nil {
		h.leave(path, err)
		return
	}
	listing := os.NewFile(uintptr(dup), path)
	names, err := listing.Readdirnames(-1)
	listing.Close()
	if err != nil {
		h.leave(path, err)
	}
	for _, name := range names {
		h.visit()
		at := filepath.Join(path, name)
		entry, st, err := look(fd, name)
		if err != nil {
			if !errors.Is(err, unix.ENOENT) {
				h.leave(at, err)
			}
			continue
		}
		// Skip entries on another filesystem or mount point.
		if st.Dev != h.dev || h.mounts[at] {
			unix.Close(entry)
			continue
		}
		h.change(entry, &st, at)
		unix.Close(entry)
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			continue
		}
		below, err := descend(fd, name, &st)
		switch {
		case errors.Is(err, errGone):
			continue
		case errors.Is(err, errLink), errors.Is(err, errNoFolder):
			h.leave(at, fmt.Errorf("replaced concurrently: %w", err))
			continue
		case err != nil:
			h.leave(at, err)
			continue
		}
		h.folder(below, at)
		unix.Close(below)
	}
}

// look opens name inside dir with O_PATH|O_NOFOLLOW to inspect the entry without following symlinks.
func look(dir int, name string) (int, unix.Stat_t, error) {
	var st unix.Stat_t
	fd, err := unix.Openat(dir, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, st, err
	}
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, st, err
	}
	return fd, st, nil
}

// descend opens child directory name inside dir and verifies its device and inode still match looked.
func descend(dir int, name string, looked *unix.Stat_t) (int, error) {
	fd, err := openFolder(dir, name)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		unix.Close(fd)
		return -1, err
	}
	if st.Dev != looked.Dev || st.Ino != looked.Ino {
		unix.Close(fd)
		return -1, errors.New("replaced by another directory during ownership update")
	}
	return fd, nil
}

// judge determines the target UID/GID (-1 to keep unchanged) and skip reason for st.
// Foreign multi-link regular files are skipped so hardlinks to external files are not reassigned.
func (h *handing) judge(st *unix.Stat_t) (int, int, string) {
	switch {
	case int(st.Uid) != h.uid:
		if st.Mode&unix.S_IFMT != unix.S_IFDIR && uint64(st.Nlink) > 1 && int(st.Uid) != h.beforeUID {
			return -1, -1, "has " + strconv.FormatUint(uint64(st.Nlink), 10) + " hardlinks owned by UID " +
				strconv.FormatUint(uint64(st.Uid), 10) + ", which may reference a file outside the directory"
		}
		return h.uid, h.gid, ""
	case h.beforeGID >= 0 && h.beforeGID != h.gid && int(st.Gid) == h.beforeGID:
		return -1, h.gid, ""
	}
	return -1, -1, ""
}

// change applies judge's UID/GID decision directly to the opened file descriptor fd.
func (h *handing) change(fd int, st *unix.Stat_t, path string) {
	uid, gid, why := h.judge(st)
	switch {
	case why != "":
		h.left = append(h.left, path+": "+why)
		return
	case uid < 0 && gid < 0:
		return
	}
	if err := unix.Fchownat(fd, "", uid, gid, unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW); err != nil {
		h.leave(path, err)
		return
	}
	h.changed++
}

// leave records an entry that could not be inspected or updated.
func (h *handing) leave(path string, err error) {
	h.left = append(h.left, path+": "+err.Error())
}

// leftover formats all skipped or failed entries into a summary string, or empty if all succeeded.
func (h *handing) leftover() string {
	if len(h.left) == 0 {
		return ""
	}
	return strconv.Itoa(len(h.left)) + " entries were not changed: " + strings.Join(h.left, ", ") + "."
}

// took formats the elapsed duration since since rounded to milliseconds.
func took(since time.Time) string {
	return time.Since(since).Round(time.Millisecond).String()
}
