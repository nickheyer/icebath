package skills

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// clean normalizes a registry-provided path and rejects empty, absolute, traversing, colon-containing, or unexpectedly nested paths.
func clean(value, field string, nested bool) (string, error) {
	raw := strings.TrimSpace(value)
	if raw == "" {
		return "", fmt.Errorf("%s cannot be empty", field)
	}
	normalized := strings.ReplaceAll(raw, `\`, "/")
	var parts []string
	for _, part := range strings.Split(normalized, "/") {
		if part != "" && part != "." {
			parts = append(parts, part)
		}
	}
	if strings.HasPrefix(normalized, "/") || len(parts) == 0 || slices.Contains(parts, "..") ||
		slices.ContainsFunc(parts, func(p string) bool { return strings.Contains(p, ":") }) || !nested && len(parts) != 1 {
		return "", fmt.Errorf("%s %q is unsafe: escapes directory or is not a plain name", field, value)
	}
	return strings.Join(parts, "/"), nil
}

// skillName validates a single safe skill directory name.
func skillName(name string) (string, error) {
	return clean(name, "skill name", false)
}

// bundlePath validates a relative file path within a skill bundle.
func bundlePath(rel string) (string, error) {
	return clean(rel, "bundle file path", true)
}

// lockPath validates a relative install path ending with the skill name.
func lockPath(installPath, name string) (string, error) {
	safe, err := skillName(name)
	if err != nil {
		return "", err
	}
	normalized, err := clean(installPath, "install path", true)
	if err != nil {
		return "", err
	}
	if parts := strings.Split(normalized, "/"); parts[len(parts)-1] != safe {
		return "", fmt.Errorf("install path %q is unsafe: escapes skills directory or traverses a symlink", installPath)
	}
	return normalized, nil
}

// installDir resolves an install path strictly inside the skills directory, rejecting symlinks.
func (r *run) installDir(installPath, name string) (string, error) {
	normalized, err := lockPath(installPath, name)
	if err != nil {
		return "", err
	}
	target := r.scope.Dir()
	root := fsx.Resolved(target)
	for _, part := range strings.Split(normalized, "/") {
		target = filepath.Join(target, part)
		if redirect(target) {
			return "", fmt.Errorf("install path %q is unsafe: escapes skills directory or traverses a symlink", installPath)
		}
	}
	dir := fsx.Resolved(target)
	if !fsx.Below(dir, root) {
		return "", fmt.Errorf("install path %q is unsafe: escapes skills directory or traverses a symlink", installPath)
	}
	return dir, nil
}

// redirect reports whether p is a symlink (or Windows junction) that could redirect traversal or deletion.
func redirect(p string) bool {
	info, err := os.Lstat(p)
	return err == nil && (info.Mode()&os.ModeSymlink != 0 || runtime.GOOS == "windows" && info.Mode()&os.ModeIrregular != 0)
}

// walkFiles returns sorted slash-separated relative file paths under root.
func walkFiles(root string) []string {
	var out []string
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if rel, err := filepath.Rel(root, p); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(out)
	return out
}

// skipped reports whether a skill file should be excluded from bundles (dotfiles, .pyc, or __pycache__).
func skipped(rel string) bool {
	base := rel[strings.LastIndex(rel, "/")+1:]
	return strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".pyc") || slices.Contains(strings.Split(rel, "/"), "__pycache__")
}
