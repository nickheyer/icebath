package tree

import (
	"regexp"
	"strings"
	"sync"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// lazyRegexp compiles expr the first time it is asked for and returns that regexp on every call.
func lazyRegexp(expr string) func() *regexp.Regexp {
	return sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(expr) })
}

// kanbanDir matches task board worktree folders, <repo>/.worktrees/t_<hex>, capturing the .worktrees folder.
var kanbanDir = lazyRegexp(`^(.*[/\\]\.worktrees)[/\\]t_[0-9a-f]+[/\\]?$`)

// windowsPath matches drive-letter paths; UNC and backslash-rooted paths are checked by prefix.
var windowsPath = lazyRegexp(`^[A-Za-z]:[/\\]`)

// suffixed matches <repo>-wt-<name> folders left by worktrees made beside their repository.
var suffixed = lazyRegexp(`^(.+)-wt-(.+)$`)

// segments splits path on either separator, dropping empty segments.
func segments(path string) []string {
	return strings.FieldsFunc(path, func(r rune) bool { return r == '/' || r == '\\' })
}

// windows reports whether path is spelled as a Windows path, which compares case-insensitively on every host.
func windows(path string) bool {
	path = strings.TrimSpace(path)
	return windowsPath().MatchString(path) || strings.HasPrefix(path, `\`) || strings.HasPrefix(path, "//")
}

// identity returns path segments for identity checks: NFC-normalized, and case-folded for Windows paths.
// Returned paths and emitted IDs keep their original spelling.
func identity(path string) []string {
	segs := segments(path)
	fold := windows(path)
	for i, seg := range segs {
		seg = norm.NFC.String(seg)
		if fold {
			seg = cases.Fold().String(seg)
		}
		segs[i] = seg
	}
	return segs
}

// key returns the canonical comparison key of path, independent of separators and trailing slashes.
func key(path string) string {
	return strings.Join(identity(path), "/")
}

// laneKey canonicalizes only the path part of a lane ID so branch names stay byte-exact.
func laneKey(lane string) string {
	for _, marker := range []string{branchMarker, kanbanMarker} {
		if root, suffix, ok := strings.Cut(lane, marker); ok {
			return key(root) + marker + suffix
		}
	}
	return key(lane)
}

// base returns the last segment of path.
func base(path string) string {
	segs := segments(path)
	if len(segs) == 0 {
		return ""
	}
	return segs[len(segs)-1]
}

// kanbanOf returns the <repo>/.worktrees folder for a task board worktree path, or empty.
func kanbanOf(path string) string {
	if m := kanbanDir().FindStringSubmatch(path); m != nil {
		return m[1]
	}
	return ""
}

// renamed replaces the last segment of path with name; an empty name yields the parent folder.
func renamed(path, name string) string {
	path = strings.TrimRight(path, `/\`)
	cut := strings.LastIndexAny(path, `/\`)
	if name == "" {
		if cut < 0 {
			return ""
		}
		return strings.TrimRight(path[:cut], `/\`)
	}
	return path[:cut+1] + name
}

// parents returns the parent segments of path, without its last segment.
func parents(path string) []string {
	segs := segments(path)
	if len(segs) == 0 {
		return nil
	}
	return segs[:len(segs)-1]
}
