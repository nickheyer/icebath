//go:build windows

package fsx

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// unjoined resolves any Windows junctions along path after symlinks have been expanded. Because a
// junction target may traverse additional symlinks or junctions, each resolved junction restarts
// symlink evaluation from the target. Dangling junctions fail like dangling symlinks.
func unjoined(path string) (string, error) {
	for range realHops {
		folder, rest, found := firstJoint(path)
		if !found {
			return path, nil
		}
		next, err := filepath.EvalSymlinks(filepath.Join(folder, rest))
		if err != nil {
			return "", err
		}
		path = next
	}
	return "", &os.PathError{Op: "resolve", Path: path, Err: syscall.ELOOP}
}

// firstJoint locates the first junction along path and returns its target directory and remaining
// subpath. It checks file mode bits first so paths without junctions only incur Lstat per segment.
func firstJoint(path string) (folder, rest string, found bool) {
	volume := filepath.VolumeName(path)
	tail := path[len(volume):]
	at := volume
	if strings.HasPrefix(tail, `\`) || strings.HasPrefix(tail, "/") {
		at += `\`
	}
	parts := strings.FieldsFunc(tail, func(r rune) bool { return r == '\\' || r == '/' })
	for i, part := range parts {
		if at == "" {
			at = part
		} else {
			at = filepath.Join(at, part)
		}
		if part == "." || part == ".." {
			continue
		}
		info, err := os.Lstat(at)
		if err != nil {
			return "", "", false
		}
		if info.Mode()&(os.ModeIrregular|os.ModeSymlink) == 0 {
			continue
		}
		if target, _, ok := Joint(at); ok {
			return target, filepath.Join(parts[i+1:]...), true
		}
	}
	return "", "", false
}
