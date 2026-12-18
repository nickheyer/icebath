package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// ErrNotElevated indicates that repairing Administrator-owned files requires an elevated Windows process.
var ErrNotElevated = errors.New("Administrator privileges are required because Administrators own the files.")

// UnsafeFileError reports that icebath refused to change permissions on Path because it is not a regular file.
type UnsafeFileError struct {
	Path string
}

func (e *UnsafeFileError) Error() string {
	return e.Path + " is not a regular file, so icebath did not change its permissions."
}

// Unwrap lets errors.Is match fs.ErrPermission.
func (e *UnsafeFileError) Unwrap() error { return fs.ErrPermission }

// Seen describes a single directory tree entry inspected for permission repair.
type Seen struct {
	Path string
	// Dir reports whether the entry is a directory. Reparse reports whether it is a symlink, junction, or other reparse point.
	Dir, Reparse bool
	// Names is the hard link count; values above 1 indicate links that may live outside the tree.
	Names int
	// Final is the resolved path after following all links, or empty if unavailable. Entries resolving outside root are skipped.
	Final string
	// Granted reports whether the current user already has full control (with inheritance for directories).
	Granted bool
	// Problem records any error encountered while inspecting the entry; these entries are retried during the grant phase.
	Problem string
}

// Grant describes a permission grant giving the current user full control of Path (inherited for directories).
// Bounded indicates a reparse point exists beneath Path, so inheritance must not propagate down the tree via icacls.
type Grant struct {
	Path    string
	Dir     bool
	Bounded bool
}

// Skip records an entry skipped or failed during repair along with the reason.
type Skip struct {
	Path, Why string
}

// Repair summarizes the planned or completed permission changes for a directory tree.
type Repair struct {
	Grants  []Grant
	Skips   []Skip
	Kept    int
	Granted int
	Failed  []Skip
}

// samePath reports whether two paths match under Windows comparison rules (case-insensitive, normalized separators, no trailing slash).
func samePath(a, b string) bool {
	clean := func(path string) string {
		return strings.TrimRight(strings.ReplaceAll(filepath.Clean(path), `\`, "/"), "/")
	}
	return strings.EqualFold(clean(a), clean(b))
}

// beneath reports whether path is strictly inside folder under Windows comparison rules.
func beneath(path, folder string) bool {
	clean := func(p string) string { return strings.TrimRight(strings.ReplaceAll(filepath.Clean(p), `\`, "/"), "/") }
	p, f := strings.ToLower(clean(path)), strings.ToLower(clean(folder))
	return strings.HasPrefix(p, f+"/")
}

// Plan builds a breadth-first repair plan for root (resolved to real) from seen entries.
// Entries without full control receive a grant, skipping reparse points, their descendants, multi-hard-link files, and targets outside root.
// Directories containing skipped descendants are marked Bounded.
func Plan(root, real string, seen []Seen) Repair {
	entries := slices.Clone(seen)
	depth := func(path string) int { return strings.Count(strings.ReplaceAll(filepath.Clean(path), `\`, "/"), "/") }
	slices.SortStableFunc(entries, func(a, b Seen) int {
		if d := depth(a.Path) - depth(b.Path); d != 0 {
			return d
		}
		return strings.Compare(strings.ToLower(a.Path), strings.ToLower(b.Path))
	})
	var out Repair
	var links []string
	left := map[string]bool{}
	skip := func(path, why string) {
		out.Skips = append(out.Skips, Skip{Path: path, Why: why})
		left[path] = true
	}
	for _, e := range entries {
		if e.Reparse {
			links = append(links, e.Path)
		}
	}
	for _, e := range entries {
		if i := slices.IndexFunc(links, func(link string) bool { return beneath(e.Path, link) }); i >= 0 {
			skip(e.Path, "descendant of reparse point "+links[i])
			continue
		}
		rel, err := filepath.Rel(root, e.Path)
		switch {
		case err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)):
			skip(e.Path, "outside "+root)
			continue
		case e.Reparse:
			skip(e.Path, "reparse point (symlink or junction)")
			continue
		case !e.Dir && e.Names > 1:
			skip(e.Path, "file has "+strconv.Itoa(e.Names)+" hard links that may extend outside "+root)
			continue
		case e.Final != "" && real != "" && !samePath(e.Final, filepath.Join(real, rel)):
			skip(e.Path, "resolves to "+e.Final+" outside "+root)
			continue
		case e.Granted && e.Problem == "":
			out.Kept++
			continue
		}
		out.Grants = append(out.Grants, Grant{Path: e.Path, Dir: e.Dir})
	}
	for i, g := range out.Grants {
		if !g.Dir {
			continue
		}
		for path := range left {
			if beneath(path, g.Path) {
				out.Grants[i].Bounded = true
				break
			}
		}
	}
	return out
}

// Remedy returns the manual shell command to restore user ownership or permissions on path.
func Remedy(path string) string {
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`From an administrator terminal, run: icacls "%s" /reset /t`, path)
	}
	return fmt.Sprintf(`Run: sudo chown -R "$(id -un)" "%s"`, path)
}
