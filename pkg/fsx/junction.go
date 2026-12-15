package fsx

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// ErrDangling is returned when symlinks are unavailable and the requested link target does not
// exist, so neither a junction nor a file copy can substitute for it.
var ErrDangling = errors.New("symlinks are unavailable here and the link target does not exist")

// LinkText returns the forward-slashed link target stored in a symlink or Windows junction at path
// (distinguished by mode) within tree root, or ok=false if path is neither.
//
// For a LinkJunction, the preserved relative link text is returned even if the junction was moved.
// For plain junctions targeting a directory inside root, the path is converted to a relative path
// from path's parent directory (keeping intermediate links when the stored path lies inside root).
func LinkText(root, path string, mode fs.FileMode) (text string, ok bool) {
	switch {
	case mode&fs.ModeSymlink != 0:
		text, err := os.Readlink(path)
		return filepath.ToSlash(text), err == nil
	case mode&fs.ModeIrregular == 0:
		return "", false
	}
	folder, text, ok := Joint(path)
	switch {
	case !ok || !filepath.IsAbs(folder):
		return "", false
	case text != "":
		return filepath.ToSlash(text), true
	}
	top, beside := Resolved(root), Resolved(filepath.Dir(path))
	for _, to := range []string{folder, Resolved(folder)} {
		if !Within(to, top) {
			continue
		}
		if rel, err := filepath.Rel(beside, to); err == nil {
			return filepath.ToSlash(rel), true
		}
	}
	return filepath.ToSlash(folder), true
}

// Relink creates a symlink at pointing to text, falling back when symlinks are refused (LinkRefused)
// to a directory junction (LinkJunction) or a regular file copy. If the target does not exist yet,
// Relink returns an error wrapping ErrDangling so callers populating a tree can retry later.
//
// Target existence is resolved via Leads. For directories, LinkJunction stores the lexical target
// path so intermediate links remain dynamic if updated later.
func Relink(text, at string) error {
	refused := os.Symlink(text, at)
	if refused == nil || !LinkRefused(refused) {
		return refused
	}
	target := filepath.FromSlash(text)
	if !filepath.IsAbs(target) && Rooted(text) {
		// Drive-relative rooted paths (such as "\foo") depend on the current volume.
		return refused
	}
	dir := Resolved(filepath.Dir(at))
	to, ok := Leads(dir, text)
	if !ok {
		return refused
	}
	info, err := os.Stat(to)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return &os.LinkError{Op: "symlink", Old: text, New: at, Err: ErrDangling}
	case err != nil:
		return err
	case info.IsDir():
		if !filepath.IsAbs(target) {
			target = filepath.Join(dir, target)
		}
		return LinkJunction(target, text, at)
	case info.Mode().IsRegular():
		return Copy(to, at)
	}
	return refused
}
