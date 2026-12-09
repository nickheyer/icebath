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

	"github.com/nickheyer/icebath/v2/internal/launch"
)

// What a hand-over of a folder and of everything below it to the account does and leaves: each entry judged and changed through a
// descriptor of that very entry, opened without following a link, so a name swapped meanwhile never turns the change onto another file
type handing struct {
	// Ids the entries are given
	uid, gid int
	// Ids the account had before its start changed them, whose files are its own whatever their names; -1 for none
	beforeUID, beforeGID int
	// Device of the folder handed and the mount points below it, neither of which a hand-over enters
	dev    uint64
	mounts map[string]bool
	// How many entries changed hands, and what was left with why, each a line a user reads
	changed int
	left    []string
	// Startup watchdog whose progress lease of the phase the walk renews, nil for none, and how many entries it visited
	lease   *launch.Startup
	phase   string
	visited int
}

// Opens the folder at the path from the root of the system, one component at a time and never through a link: a component that is a link is
// refused, and so is a folder above it, or the folder itself when whole, that belongs to neither root nor this process's user or that others
// can change without the sticky bit, since someone else could swap what is below it. With made other than zero a missing component is made,
// as 0755 above and with that mode for the last
func openPath(path string, made uint32, whole bool) (int, error) {
	return openTrusting(path, made, whole, -1)
}

// Opens the folder at the path as openPath does, a folder above it that belongs to the owner trusted too, owner -1 for none: a hand-over
// to that owner of a folder below their own, as their home is, changes nothing a swap of theirs could turn elsewhere, every entry being
// changed through a descriptor opened without following a link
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
			return -1, fmt.Errorf("%s goes through the link %s, which icebath never follows here. Use the folder's real path.", path, at)
		case errors.Is(err, errNoFolder):
			return -1, fmt.Errorf("%s is not a folder.", at)
		case errors.Is(err, errGone):
			return -1, fmt.Errorf("%s is not there.", at)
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

// What stands at a name that could not be opened as a folder, as a look at the name itself tells it
var (
	errLink     = errors.New("it is a link, which icebath never follows here")
	errNoFolder = errors.New("it is not a folder")
	errGone     = errors.New("it is not there")
)

// Opens the entry of the folder as a folder of its own, never through a link. Linux refuses a link opened with O_DIRECTORY and O_NOFOLLOW
// with ENOTDIR, as it refuses a file, and ELOOP only without O_DIRECTORY, so a refusal is told by a look at the name itself, not followed:
// errLink for a link, errNoFolder for anything else that is no folder, errGone for a name that is not there or went away meanwhile. A
// folder found there by that look was swapped in after the open, and is refused as no folder too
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

// Why no one but root, this process's user or the owner, -1 for none, can change what is in the folder: nil when it belongs to one of them
// and takes no writes of others, or only under the sticky bit, which keeps others from what is not theirs
func trusted(fd int, path string, owner int) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return err
	}
	if st.Uid != 0 && int(st.Uid) != os.Geteuid() && (owner < 0 || int(st.Uid) != owner) {
		return fmt.Errorf("%s belongs to the user %d, who could swap what is in it.", path, st.Uid)
	}
	if st.Mode&0o022 != 0 && st.Mode&unix.S_ISVTX == 0 {
		return fmt.Errorf("%s takes writes from others than its owner, who could swap what is in it.", path)
	}
	return nil
}

// Hands the folder at the path and everything below it to the ids: opened as openPath opens it, a folder above it of the user of those ids
// trusted too, the folder of a link or one others can swap refused, then walked depth first through descriptors, never entering a link,
// another file system or a mount point. The walk holds a progress lease of the phase on the startup watchdog given, nil for none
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

// Counts an entry the walk visited, renewing its progress lease every handRenew entries
func (h *handing) visit() {
	h.visited++
	if h.visited%handRenew == 0 {
		h.lease.Lease(handLease, h.phase)
	}
}

// Mount points below the path as this process sees them in /proc/self/mountinfo, its own escapes of spaces and the like undone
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

// Text of a field of mountinfo, whose spaces, tabs, line breaks and backslashes are written as three octal digits after a backslash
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

// Hands every entry of the open folder to the ids and walks each folder below it: one descriptor held for each level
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
		// What is mounted below the folder is the user's, its own root among it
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
			h.leave(at, fmt.Errorf("it was swapped meanwhile, and %w", err))
			continue
		case err != nil:
			h.leave(at, err)
			continue
		}
		h.folder(below, at)
		unix.Close(below)
	}
}

// Descriptor of the entry of the folder and what it is, opened as the entry itself, a link as the link, never what it names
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

// Opens the folder below to walk it, only while its name still holds the very folder looked at: one swapped for a link or a file meanwhile
// is refused as openFolder tells it (errLink, errNoFolder), one gone as errGone, one swapped for another folder by its identity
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
		return -1, errors.New("it was swapped for another folder while its owner was being changed")
	}
	return fd, nil
}

// Ids an entry of what it is takes, -1 for one it keeps, and why it is left when it is: one of another owner takes both ids, unless it is no
// folder and has more names than one while it is neither the account's nor was before, as it may be another name of a file outside the
// folder. One of the account whose group is the gid the account had before takes the new one. Every other keeps its ids
func (h *handing) judge(st *unix.Stat_t) (int, int, string) {
	switch {
	case int(st.Uid) != h.uid:
		if st.Mode&unix.S_IFMT != unix.S_IFDIR && uint64(st.Nlink) > 1 && int(st.Uid) != h.beforeUID {
			return -1, -1, "it has " + strconv.FormatUint(uint64(st.Nlink), 10) + " names and belongs to the user " +
				strconv.FormatUint(uint64(st.Uid), 10) + ", so it may be a file outside the folder under another name"
		}
		return h.uid, h.gid, ""
	case h.beforeGID >= 0 && h.beforeGID != h.gid && int(st.Gid) == h.beforeGID:
		return -1, h.gid, ""
	}
	return -1, -1, ""
}

// Gives the entry open at the descriptor the ids it takes, through that descriptor: the inode judged is the inode changed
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

// Notes an entry the hand-over could not judge or change
func (h *handing) leave(path string, err error) {
	h.left = append(h.left, path+": "+err.Error())
}

// leftover returns every entry the hand-over did not change, with the reason, as one line a user reads. It is empty when every entry
// changed.
func (h *handing) leftover() string {
	if len(h.left) == 0 {
		return ""
	}
	return strconv.Itoa(len(h.left)) + " entries were not changed: " + strings.Join(h.left, ", ") + "."
}

// How long a hand-over took, as the log says it
func took(since time.Time) string {
	return time.Since(since).Round(time.Millisecond).String()
}
