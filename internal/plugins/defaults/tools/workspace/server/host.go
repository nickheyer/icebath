package server

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// hostPlace serves a workspace whose files are on this computer.
type hostPlace struct {
	// dir is the workspace folder and user the home folder.
	dir, user string
}

func (h *hostPlace) folder() string               { return h.dir }
func (h *hostPlace) home() string                 { return h.user }
func (h *hostPlace) local() bool                  { return true }
func (h *hostPlace) renames(context.Context) bool { return true }

func (h *hostPlace) normalize(path string) (string, error) {
	raw, err := rawPath(path)
	if err != nil {
		return "", err
	}
	switch {
	case raw == "~":
		raw = h.user
	case strings.HasPrefix(raw, "~/") || strings.HasPrefix(raw, `~\`):
		raw = filepath.Join(h.user, raw[2:])
	case !filepath.IsAbs(raw):
		raw = filepath.Join(h.dir, raw)
	}
	return steady(raw, filepath.Clean), nil
}

// hostCode maps an operating system error to a workspace code.
func hostCode(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrNotExist):
		return failure(codeMissing, "")
	case errors.Is(err, fs.ErrPermission):
		return failure(codeDenied, "")
	case errors.Is(err, fs.ErrExist):
		return failure(codeTaken, "")
	case errors.Is(err, fs.ErrInvalid):
		return failure(codeInvalid, "")
	}
	return failure(codeBroken, "")
}

func (h *hostPlace) list(_ context.Context, path string) ([]entry, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, hostCode(err)
	}
	if !info.IsDir() {
		return nil, failure(codeNotFolder, "")
	}
	children, err := os.ReadDir(path)
	if err != nil {
		return nil, hostCode(err)
	}
	out := make([]entry, 0, len(children))
	for _, child := range children {
		full := filepath.Join(path, child.Name())
		folder := child.IsDir()
		if child.Type()&fs.ModeSymlink != 0 {
			// A link to a folder opens as a folder.
			if target, err := os.Stat(full); err == nil {
				folder = target.IsDir()
			}
		}
		out = append(out, entry{name: child.Name(), path: full, folder: folder})
	}
	return out, nil
}

// open opens path and checks that it is a regular file without blocking on FIFOs or dropping in-process SQLite POSIX locks.
func open(path string) (*sqlitex.RegularFile, os.FileInfo, error) {
	f, info, err := sqlitex.OpenRegular(path)
	if err != nil {
		if errors.Is(err, sqlitex.ErrNotRegular) {
			return nil, nil, failure(codeNotFile, "")
		}
		return nil, nil, hostCode(err)
	}
	return f, info, nil
}

func (h *hostPlace) read(_ context.Context, path string, most, limit int64) ([]byte, int64, string, error) {
	f, info, err := open(path)
	if err != nil {
		return nil, 0, "", err
	}
	defer f.Close()
	size := info.Size()
	if size > most {
		return nil, size, path, failure(codeTooBig, "")
	}
	want := size
	if limit >= 0 && limit < want {
		want = limit
	}
	data, err := io.ReadAll(io.LimitReader(f, want))
	if err != nil {
		return nil, size, path, hostCode(err)
	}
	return data, size, path, nil
}

func (h *hostPlace) probe(_ context.Context, path string) (string, int64, string, error) {
	resolved, err := fsx.Real(path)
	if err != nil {
		return "", 0, "", hostCode(err)
	}
	if !filepath.IsAbs(resolved) {
		if resolved, err = filepath.Abs(resolved); err != nil {
			return "", 0, "", hostCode(err)
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", 0, "", hostCode(err)
	}
	if !info.Mode().IsRegular() {
		return "", 0, "", failure(codeNotFile, "")
	}
	// The resolved path is vetted, then read through normalize: a name normalize would rewrite is refused.
	if steady(resolved, filepath.Clean) != resolved {
		return "", 0, "", failure(codeInvalid, "")
	}
	stamp := strconv.FormatInt(info.Size(), 10) + " " + strconv.FormatInt(info.ModTime().UnixNano(), 10) + identity(info)
	return resolved, info.Size(), stamp, nil
}

func (h *hostPlace) chunk(_ context.Context, path string, offset, length int64) ([]byte, error) {
	f, _, err := open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data := make([]byte, length)
	n, err := f.ReadAt(data, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, hostCode(err)
	}
	return data[:n], nil
}

func (h *hostPlace) write(_ context.Context, path, text string) (string, int64, error) {
	if len(text) > writeMost {
		return "", 0, failure(codeTooBig, "The text is larger than the 16 MiB write limit.")
	}
	parent, err := os.Stat(filepath.Dir(path))
	if err != nil || !parent.IsDir() {
		return "", 0, failure(codeMissing, "The folder that should hold the file does not exist.")
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return "", 0, failure(codeNotFile, "")
	}
	if err := fsx.Replace(path, []byte(text), 0o644); err != nil {
		return "", 0, hostCode(err)
	}
	return path, int64(len(text)), nil
}

func (h *hostPlace) footprint(_ context.Context, path string) ([]string, error) {
	out := []string{path}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, hostCode(err)
	}
	if !info.IsDir() {
		return out, nil
	}
	err = filepath.WalkDir(path, func(at string, _ fs.DirEntry, err error) error {
		if err != nil {
			return hostCode(err)
		}
		if at == path {
			return nil
		}
		if out = append(out, at); len(out) > renameMost {
			return failure(codeInvalid, "The folder holds more than 10,000 entries, too many to rename here.")
		}
		return nil
	})
	if err != nil {
		if _, ok := errors.AsType[*fsError](err); ok {
			return nil, err
		}
		return nil, hostCode(err)
	}
	return out, nil
}

func (h *hostPlace) isLink(_ context.Context, path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode()&fs.ModeSymlink != 0
}

func (h *hostPlace) rename(_ context.Context, path, destination string) error {
	source, err := os.Lstat(path)
	if err != nil {
		return hostCode(err)
	}
	if filepath.Base(path) == filepath.Base(destination) {
		return nil
	}
	if taken, err := os.Lstat(destination); err == nil {
		// A case-only rename on a file system that ignores case finds the source under the new name.
		if !os.SameFile(source, taken) || !strings.EqualFold(filepath.Base(path), filepath.Base(destination)) {
			return failure(codeTaken, "")
		}
		return hostCode(os.Rename(path, destination))
	}
	return hostCode(fsx.RenameFresh(path, destination))
}

func (h *hostPlace) gitRoot(_ context.Context, path string) string {
	probe := path
	if info, err := os.Stat(probe); err != nil || !info.IsDir() {
		probe = filepath.Dir(probe)
	}
	for {
		if _, err := os.Lstat(filepath.Join(probe, ".git")); err == nil {
			return probe
		}
		parent := filepath.Dir(probe)
		if parent == probe {
			return ""
		}
		probe = parent
	}
}

// resolve resolves symlinks along path (including dangling symlinks whose target does not yet exist), returning "" on link loops.
func (h *hostPlace) resolve(_ context.Context, path string) string {
	if fsx.Loops(path) {
		return ""
	}
	cur := path
	for range 40 {
		if !filepath.IsAbs(cur) {
			if abs, err := filepath.Abs(cur); err == nil {
				cur = abs
			}
		}
		cur = filepath.Clean(cur)
		if real, err := fsx.Real(cur); err == nil {
			return real
		}
		var suffix []string
		probe := cur
		advanced := false
		for {
			info, err := os.Lstat(probe)
			if err == nil {
				if info.Mode()&fs.ModeSymlink != 0 {
					link, rerr := os.Readlink(probe)
					if rerr != nil {
						return ""
					}
					if !filepath.IsAbs(link) {
						base, berr := fsx.Real(filepath.Dir(probe))
						if berr != nil {
							return ""
						}
						link = filepath.Join(base, link)
					}
					parts := append([]string{link}, suffix...)
					cur = filepath.Join(parts...)
					advanced = true
					break
				}
				resolved := fsx.Resolved(probe)
				parts := append([]string{resolved}, suffix...)
				return filepath.Join(parts...)
			}
			parent := filepath.Dir(probe)
			if parent == probe {
				return fsx.Resolved(cur)
			}
			suffix = append([]string{filepath.Base(probe)}, suffix...)
			probe = parent
		}
		if !advanced {
			return fsx.Resolved(cur)
		}
	}
	return ""
}

func (h *hostPlace) gitHead(_ context.Context, root string) string {
	dir := filepath.Join(root, ".git")
	if info, err := os.Lstat(dir); err == nil && info.Mode().IsRegular() {
		// A linked worktree or submodule keeps its repository elsewhere and names it in a .git file.
		pointer, err := headOf(dir)
		gitdir, ok := strings.CutPrefix(strings.TrimSpace(pointer), "gitdir:")
		if err != nil || !ok {
			return ""
		}
		if dir = strings.TrimSpace(gitdir); !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}
	}
	head, err := headOf(filepath.Join(dir, "HEAD"))
	if err != nil {
		return ""
	}
	return head
}

// headOf returns at most headMost bytes of the regular file at path.
func headOf(path string) (string, error) {
	f, _, err := open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, headMost))
	return string(data), err
}
