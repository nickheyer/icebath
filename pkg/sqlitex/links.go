package sqlitex

import (
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// plantedText is the message for a database path that is a symbolic link icebath refuses to follow
const plantedText = "icebath won't use the database at %s, because the path is a symbolic link that icebath does not follow. icebath " +
	"follows a link only at the database file itself, and only when your user made the link and owns its target file, which must exist. " +
	"Remove the link or replace it with the target file, then try again."

// Planted is the error for a database path that is a symbolic link icebath refuses to follow: a link at the database file that another
// user made, a link to a file that another user owns or to a missing file, a link at a journal path, or a link swapped in after the path
// was checked. errors.Is matches it to syscall.ELOOP
type Planted struct {
	Path string
}

func (p *Planted) Error() string {
	return fmt.Sprintf(plantedText, p.Path)
}

// Unwrap returns syscall.ELOOP, the error that the system gives for a no-follow open on a link
func (p *Planted) Unwrap() error {
	return syscall.ELOOP
}

// RefusePlanted returns a *Planted error when the path is a symbolic link that OwnLink does not accept. A path that is missing, cannot be
// read or is not a link passes. The caller passes the path that the user configured, before anything resolves it, because the resolved
// path no longer shows the link
func RefusePlanted(path string) error {
	link, err := os.Lstat(path)
	if err != nil || link.Mode()&fs.ModeSymlink == 0 || OwnLink(path, link) {
		return nil
	}
	return &Planted{Path: path}
}

// OwnLink reports whether the symbolic link at path, described by link from os.Lstat, is a link that the user made to a database they own:
// the user running icebath owns the link and its target, and the target exists. A link to a missing target fails, because SQLite would
// create the database wherever the link points, such as an empty mount point while its volume is away
func OwnLink(path string, link fs.FileInfo) bool {
	return link.Mode()&fs.ModeSymlink != 0 && trusts(owners(), ownerAt(path, true), ownerAt(path, false))
}

// trusts reports whether both the link owner and the target owner appear in trusted. An empty owner stands for an owner that the system
// did not report or for a missing target, and never counts as trusted
func trusts(trusted []string, link, target string) bool {
	return link != "" && target != "" && slices.Contains(trusted, link) && slices.Contains(trusted, target)
}

// ChmodPinned sets the mode on the regular file at path. It never follows a symbolic link and never opens a descriptor that releases locks
// when it closes. Closing an ordinary descriptor on a database file releases every POSIX lock that this process has on the file, even
// while a SQLite connection is using it, so ChmodPinned is the safe way to tighten a file that may be open. A link at path returns a
// *Planted error, also a link swapped in after the caller checked the path, and the link target keeps its mode. ChmodPinned does nothing
// to a path that is not a regular file. On Windows the mode sets only the read-only attribute, the way os.Chmod does there
func ChmodPinned(path string, mode fs.FileMode) error {
	return chmodPinned(path, mode)
}
