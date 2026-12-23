package terminal

import (
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Exposure describes which host directories a sandbox can write to: read-write bind mounts ordered by sandbox path, plus the
// sandbox's home and temporary directories. Guards inspect sandbox commands through an Exposure by resolving paths in sandbox
// space first and mapping them back to host paths afterward. Any sandbox path outside every mount belongs only to the sandbox,
// cannot be read on the host, and cannot modify host files. Sandbox paths are absolute and slash-separated, and methods also accept
// paths written with the host separator.
type Exposure struct {
	// Read-write bind mounts sorted by decreasing sandbox path length so nested mounts take precedence.
	Mounts []Mount
	// Home directory inside the sandbox, or empty if the backend did not report one.
	Home string
	// Temporary directory inside the sandbox (defaults to /tmp).
	Temp string
}

// exposedHops limits symlink hops followed by Resolved, matching typical kernel limits.
const exposedHops = 40

// Exposure returns the read-write host mount map for the lease's sandbox.
func (l *Lease) Exposure() *Exposure {
	e := &Exposure{Temp: "/tmp"}
	if l == nil || l.Env == nil {
		return e
	}
	for _, m := range l.HostMounts() {
		if inside := sandboxPath(m.Sandbox); inside != "" && m.Host != "" {
			e.Mounts = append(e.Mounts, Mount{Host: m.Host, Sandbox: inside})
		}
	}
	slices.SortStableFunc(e.Mounts, func(a, b Mount) int { return len(b.Sandbox) - len(a.Sandbox) })
	e.Home = sandboxPath(strings.TrimSpace(l.Env.SandboxHome()))
	if temp := sandboxPath(strings.TrimSpace(l.Env.TempDir())); temp != "" {
		e.Temp = temp
	}
	return e
}

// sandboxPath normalizes p as a clean, slash-separated absolute sandbox path, or returns "" if p is not rooted.
func sandboxPath(p string) string {
	p = filepath.ToSlash(p)
	if !strings.HasPrefix(p, "/") {
		return ""
	}
	return path.Clean(p)
}

// at returns the index of the mount containing the cleaned sandbox path clean and the relative subpath below it, or -1 if unmounted.
func (e *Exposure) at(clean string) (int, string) {
	for i, m := range e.Mounts {
		switch {
		case clean == m.Sandbox:
			return i, ""
		case m.Sandbox == "/":
			return i, clean[1:]
		case strings.HasPrefix(clean, m.Sandbox+"/"):
			return i, clean[len(m.Sandbox)+1:]
		}
	}
	return -1, ""
}

// Host maps sandbox path p to its corresponding host path, or returns "" if p is not inside any mount. Callers should resolve
// symlinks first with Resolved so .. segments climb from link targets.
func (e *Exposure) Host(p string) string {
	clean := sandboxPath(p)
	if e == nil || clean == "" {
		return ""
	}
	i, rest := e.at(clean)
	if i < 0 {
		return ""
	}
	return filepath.Join(e.Mounts[i].Host, filepath.FromSlash(rest))
}

// Below returns the host directories for all mounts nested strictly under sandbox path p, which recursive operations on p also reach.
func (e *Exposure) Below(p string) []string {
	clean := sandboxPath(p)
	if e == nil || clean == "" {
		return nil
	}
	prefix := strings.TrimSuffix(clean, "/") + "/"
	var out []string
	for _, m := range e.Mounts {
		if m.Sandbox != clean && strings.HasPrefix(m.Sandbox, prefix) {
			out = append(out, m.Host)
		}
	}
	return out
}

// Leading returns the immediate child directory names inside sandbox path p that lead down to a mounted directory.
func (e *Exposure) Leading(p string) []string {
	clean := sandboxPath(p)
	if e == nil || clean == "" {
		return nil
	}
	prefix := strings.TrimSuffix(clean, "/") + "/"
	var out []string
	for _, m := range e.Mounts {
		if rest, ok := strings.CutPrefix(m.Sandbox, prefix); ok && rest != "" {
			if name, _, _ := strings.Cut(rest, "/"); !slices.Contains(out, name) {
				out = append(out, name)
			}
		}
	}
	return out
}

// Seen returns every visible sandbox path that maps to host path host, skipping mounts shadowed by a more specific mount at the same
// location. Symlinks on host and mount roots are resolved first, with case-folded fallback for case-insensitive host filesystems.
func (e *Exposure) Seen(host string) []string {
	if e == nil || host == "" {
		return nil
	}
	target := fsx.Resolved(host)
	var out []string
	for i, m := range e.Mounts {
		root := fsx.Resolved(m.Host)
		rel, err := filepath.Rel(root, target)
		if err != nil || !filepath.IsLocal(rel) {
			rel, err = filepath.Rel(fsx.FoldAll(root), fsx.FoldAll(target))
			if err != nil || !filepath.IsLocal(rel) {
				continue
			}
		}
		inside := path.Join(m.Sandbox, filepath.ToSlash(rel))
		if holder, _ := e.at(inside); holder == i && !slices.Contains(out, inside) {
			out = append(out, inside)
		}
	}
	return out
}

// mountPoint synthesizes directory metadata for a sandbox directory that exists above a mount point.
type mountPoint string

func (m mountPoint) Name() string     { return path.Base(string(m)) }
func (mountPoint) Size() int64        { return 0 }
func (mountPoint) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (mountPoint) ModTime() time.Time { return time.Time{} }
func (mountPoint) IsDir() bool        { return true }
func (mountPoint) Sys() any           { return nil }

// missing builds a not-exist error for a sandbox-private path that is not exposed on the host.
func missing(op, p string) error {
	return &fs.PathError{Op: op, Path: p, Err: fs.ErrNotExist}
}

// Lstat returns metadata for sandbox path p without following a trailing symlink: host metadata for mounted paths, a synthetic
// directory for ancestors of mounts, or ErrNotExist for unmounted sandbox paths. Callers should resolve parent symlinks first.
func (e *Exposure) Lstat(p string) (os.FileInfo, error) {
	if host := e.Host(p); host != "" {
		return os.Lstat(host)
	}
	if len(e.Leading(p)) > 0 {
		return mountPoint(sandboxPath(p)), nil
	}
	return nil, missing("lstat", p)
}

// Readlink returns the slash-separated symlink target at sandbox path p if p is a symlink inside a mounted directory.
func (e *Exposure) Readlink(p string) (string, error) {
	host := e.Host(p)
	if host == "" {
		return "", missing("readlink", p)
	}
	info, err := os.Lstat(host)
	if err != nil {
		return "", err
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return "", &fs.PathError{Op: "readlink", Path: p, Err: fs.ErrInvalid}
	}
	link, err := os.Readlink(host)
	return filepath.ToSlash(link), err
}

// ReadDir lists entries in sandbox directory p visible from the host, merging host entries for mounted directories with synthetic
// child directories that lead to nested mounts. Unmounted directories with no nested mounts return ErrNotExist.
func (e *Exposure) ReadDir(p string) ([]os.DirEntry, error) {
	var entries []os.DirEntry
	host, leading := e.Host(p), e.Leading(p)
	if host == "" && len(leading) == 0 {
		return nil, missing("open", p)
	}
	if host != "" {
		listed, err := os.ReadDir(host)
		if err != nil && len(leading) == 0 {
			return nil, err
		}
		entries = listed
	}
	clean := sandboxPath(p)
	for _, name := range leading {
		if !slices.ContainsFunc(entries, func(entry os.DirEntry) bool { return entry.Name() == name }) {
			entries = append(entries, fs.FileInfoToDirEntry(mountPoint(path.Join(clean, name))))
		}
	}
	slices.SortFunc(entries, func(a, b os.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	return entries, nil
}

// Resolved resolves symlinks along sandbox path p in sandbox space, following mounted symlinks before applying .. segments.
// Missing or sandbox-private components stay as written, and relative paths are returned unchanged.
func (e *Exposure) Resolved(p string) string {
	rest := filepath.ToSlash(p)
	if !strings.HasPrefix(rest, "/") {
		return p
	}
	dest := "/"
	for hops := 0; ; {
		rest = strings.TrimLeft(rest, "/")
		if rest == "" {
			return dest
		}
		name, after, _ := strings.Cut(rest, "/")
		rest = after
		switch name {
		case ".":
			continue
		case "..":
			dest = path.Dir(dest)
			continue
		}
		next := path.Join(dest, name)
		link, err := e.Readlink(next)
		if err != nil || link == "" || hops == exposedHops {
			dest = next
			continue
		}
		hops++
		if strings.HasPrefix(link, "/") {
			dest = "/"
		}
		rest = link + "/" + rest
	}
}
