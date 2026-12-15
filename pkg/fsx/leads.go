package fsx

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Leads resolves where a symbolic link in dir with target text points, following any links along the way using the
// current OS's path rules. It returns ok == false if resolution hits a link cycle or uses an unsupported drive-relative
// target on Windows.
//
// Path semantics differ across operating systems: Windows resolves ".." lexically against the link's directory before
// following reparse points, while Unix resolves components one at a time so ".." climbs out of a symlink's target
// directory. Dangling symlinks and dangling junctions are still followed by their stored targets so containment checks
// remain valid if those targets are created later.
func Leads(dir, text string) (place string, ok bool) {
	if Loops(dir) {
		return "", false
	}
	sep := string(filepath.Separator)
	target := filepath.FromSlash(text)
	at := Resolved(dir)
	if runtime.GOOS == "windows" {
		return leadsWindows(at, target)
	}
	if filepath.IsAbs(target) {
		at = sep
	}
	names := strings.Split(target, sep)
	for hops := 0; len(names) > 0; {
		name := names[0]
		names = names[1:]
		switch name {
		case "", ".":
			continue
		case "..":
			at = filepath.Dir(at)
			continue
		}
		next := filepath.Join(at, name)
		held, err := os.Readlink(next)
		if err != nil {
			at = next
			continue
		}
		if hops++; hops > mostHops {
			return "", false
		}
		if filepath.IsAbs(held) {
			at = sep
		}
		names = append(strings.Split(held, sep), names...)
	}
	return at, true
}

// joinWindows combines a resolved base directory with a Windows link target using lexical normalization.
// It returns ok == false for drive-relative paths (such as "C:foo") that depend on the process working directory.
func joinWindows(base, target string) (string, bool) {
	vol := filepath.VolumeName(target)
	switch {
	case vol != "":
		if !filepath.IsAbs(target) && !strings.HasPrefix(vol, `\\`) {
			return "", false
		}
		return filepath.Clean(target), true
	case strings.HasPrefix(target, `\`):
		// Volume-root-relative paths (such as "\x") resolve against the link's own volume.
		return filepath.Clean(filepath.VolumeName(base) + target), true
	default:
		return filepath.Join(base, target), true
	}
}

// leadsWindows resolves a Windows link target from base directory at, following both live and dangling symlinks and
// junctions with a hop limit so cycles return ok == false.
func leadsWindows(at, target string) (string, bool) {
	cur, ok := joinWindows(at, target)
	if !ok {
		return "", false
	}
	for hops := 0; ; {
		vol := filepath.VolumeName(cur)
		tail := cur[len(vol):]
		walk := vol
		if strings.HasPrefix(tail, `\`) {
			walk += `\`
		}
		parts := strings.FieldsFunc(tail, func(r rune) bool { return r == '\\' })
		expanded := false
		for i, part := range parts {
			next := filepath.Join(walk, part)
			held, isLink := readWindowsLink(next)
			if !isLink {
				walk = next
				continue
			}
			if hops++; hops > mostHops {
				return "", false
			}
			held = filepath.FromSlash(held)
			if rest, ok := strings.CutPrefix(held, `\??\`); ok {
				if strings.HasPrefix(strings.ToUpper(rest), "VOLUME{") {
					held = `\\?\` + rest
				} else {
					held = rest
				}
			}
			nextBase, ok := joinWindows(walk, held)
			if !ok {
				return "", false
			}
			if i+1 < len(parts) {
				cur = filepath.Join(append([]string{nextBase}, parts[i+1:]...)...)
			} else {
				cur = nextBase
			}
			expanded = true
			break
		}
		if !expanded {
			return walk, true
		}
	}
}

// readWindowsLink reads the raw target from a Windows symlink or junction (live or dangling), or returns false.
func readWindowsLink(path string) (string, bool) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", false
	}
	if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
		return "", false
	}
	if folder, _, ok := Joint(path); ok {
		return folder, true
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	held, err := os.Readlink(path)
	if err != nil {
		return "", false
	}
	return held, true
}
