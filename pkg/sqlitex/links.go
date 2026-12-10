package sqlitex

import (
	"fmt"
	"io/fs"
	"os"
	"slices"
	"syscall"
)

// plantedText is the error message for a rejected symbolic link at a database or sidecar path.
const plantedText = "icebath refuses to open the database at %s because the path is an untrusted symbolic link. icebath follows a symlink " +
	"only on the main database file when your user created the link and owns the existing target file. Remove the link or replace it with " +
	"the target file, then retry."

// Planted indicates a rejected symbolic link (e.g., wrong owner, dangling target, sidecar symlink, or symlink swapped in after validation).
// errors.Is matches it against syscall.ELOOP.
type Planted struct {
	Path string
}

func (p *Planted) Error() string {
	return fmt.Sprintf(plantedText, p.Path)
}

// Unwrap returns syscall.ELOOP.
func (p *Planted) Unwrap() error {
	return syscall.ELOOP
}

// RefusePlanted returns *Planted if path is a symbolic link not accepted by OwnLink.
// Callers must pass the un-resolved configured path before symlink resolution.
func RefusePlanted(path string) error {
	link, err := os.Lstat(path)
	if err != nil || link.Mode()&fs.ModeSymlink == 0 || OwnLink(path, link) {
		return nil
	}
	return &Planted{Path: path}
}

// OwnLink reports whether link at path (from os.Lstat) is owned by the current user and points to an existing file owned by the current user.
func OwnLink(path string, link fs.FileInfo) bool {
	return link.Mode()&fs.ModeSymlink != 0 && trusts(owners(), ownerAt(path, true), ownerAt(path, false))
}

// trusts reports whether both link and target appear in trusted (empty owners are never trusted).
func trusts(trusted []string, link, target string) bool {
	return link != "" && target != "" && slices.Contains(trusted, link) && slices.Contains(trusted, target)
}

// ChmodPinned sets mode on the regular file at path without following symlinks or closing descriptors that could release POSIX locks.
// It returns *Planted if path is a symlink and is a no-op for non-regular files.
func ChmodPinned(path string, mode fs.FileMode) error {
	return chmodPinned(path, mode)
}
