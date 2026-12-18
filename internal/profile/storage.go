package profile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const managedKeptPrefix = "the package manager "

// StorageError indicates an unavailable data or profile directory (distinct from invalid settings).
type StorageError struct {
	Path  string
	Links []string
	Err   error
}

func (e *StorageError) Error() string {
	var b strings.Builder
	b.WriteString("icebath cannot use directory ")
	b.WriteString(e.Path)
	if e.Err != nil {
		cause := strings.TrimRight(e.Err.Error(), ".")
		b.WriteString(": ")
		b.WriteString(cause)
		b.WriteByte('.')
	} else {
		b.WriteByte('.')
	}
	if len(e.Links) > 0 {
		b.WriteString(" Symlinks along path: ")
		b.WriteString(strings.Join(e.Links, "; "))
		b.WriteByte('.')
	}
	b.WriteString(" Verify the directory, symlink targets, mounted drives, and permissions, then restart icebath. icebath will not replace symlinks or create symlink targets.")
	return b.String()
}

func (e *StorageError) Unwrap() error {
	return e.Err
}

// linkTarget returns the readlink target and true when path is a symlink or a Windows reparse link (junction or mount point)
func linkTarget(path string, info fs.FileInfo) (string, bool) {
	if info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 {
		return "", false
	}
	target, err := os.Readlink(path)
	if err != nil && info.Mode()&fs.ModeSymlink == 0 {
		return "", false
	}
	return target, true
}

// Links inspects path components from the volume root down, returning "link -> target" entries and the first non-directory or missing-target error.
func Links(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	if !filepath.IsAbs(path) {
		if abs, err := filepath.Abs(path); err == nil {
			path = abs
		} else {
			path = filepath.Clean(path)
		}
	} else {
		path = filepath.Clean(path)
	}
	var prefixes []string
	for cur := path; ; cur = filepath.Dir(cur) {
		prefixes = append(prefixes, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
	}
	slices.Reverse(prefixes)
	var found []string
	var firstErr error
	for _, part := range prefixes {
		info, err := os.Lstat(part)
		if err != nil {
			break
		}
		target, linked := linkTarget(part, info)
		if !linked {
			continue
		}
		if target != "" {
			found = append(found, part+" -> "+target)
		} else {
			found = append(found, part)
		}
		if firstErr != nil {
			continue
		}
		targetInfo, serr := os.Stat(part)
		switch {
		case serr == nil && !targetInfo.IsDir():
			if target != "" {
				firstErr = fmt.Errorf("%s points to %s, which is not a directory", part, target)
			} else {
				firstErr = fmt.Errorf("%s does not point to a directory", part)
			}
		case serr != nil && errors.Is(serr, fs.ErrNotExist):
			if target != "" {
				firstErr = fmt.Errorf("%s points to %s, which does not exist", part, target)
			} else {
				firstErr = fmt.Errorf("%s points to a missing directory", part)
			}
		case serr != nil:
			if target != "" {
				firstErr = fmt.Errorf("%s points to %s, which is unavailable: %w", part, target, serr)
			} else {
				firstErr = fmt.Errorf("%s is unavailable: %w", part, serr)
			}
		}
	}
	return found, firstErr
}

// operatorLinked reports whether root or any path segment below it down to dir is a symlink (ignoring symlinks above root).
func operatorLinked(root, dir string) bool {
	if root == "" || dir == "" {
		return false
	}
	cleanRoot := filepath.Clean(root)
	cleanDir := filepath.Clean(dir)
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	if info, err := os.Lstat(cleanRoot); err == nil {
		if _, linked := linkTarget(cleanRoot, info); linked {
			return true
		}
	}
	if rel == "." {
		return false
	}
	cur := cleanRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		if info, err := os.Lstat(cur); err == nil {
			if _, linked := linkTarget(cur, info); linked {
				return true
			}
		}
	}
	return false
}

// ensure creates dir without creating symlink targets; for package-managed homes, root must already exist.
func (p *Profiles) ensure(dir string, h home.Home) error {
	return p.storage(dir, h, true)
}

// probe refuses what ensure refuses for the parts of dir's path that exist, and creates nothing, so a missing folder stays missing.
func (p *Profiles) probe(dir string, h home.Home) error {
	return p.storage(dir, h, false)
}

// storage checks the path to dir and, when making is set, creates the folders missing along it.
func (p *Profiles) storage(dir string, h home.Home, making bool) error {
	found, err := Links(dir)
	if err != nil {
		return &StorageError{Path: dir, Links: found, Err: err}
	}
	root := h.Root
	if root == "" && p != nil && p.config != nil {
		root = p.config.Dir()
	}
	if root != "" && !fsx.Within(dir, root) {
		if rootLinks, rerr := Links(root); rerr != nil {
			return &StorageError{Path: root, Links: rootLinks, Err: rerr}
		}
	}
	if strings.HasPrefix(h.Kept, managedKeptPrefix) {
		manager := strings.TrimPrefix(h.Kept, managedKeptPrefix)
		if manager == "" {
			manager = "the package manager"
		}
		return ensureManaged(root, dir, manager, h.Made, found, making)
	}
	if !making {
		if err := unmade(dir); err != nil {
			return &StorageError{Path: dir, Links: found, Err: err}
		}
		return nil
	}
	mode := h.Made
	if mode == 0 {
		mode = home.Private
	}
	if err := fsx.MakeUserDir(dir, mode); err != nil {
		return &StorageError{Path: dir, Links: found, Err: err}
	}
	return nil
}

// unmade returns the error making dir with os.MkdirAll would return because a part of its path exists and is not a folder, without
// making anything. As for os.MkdirAll, the first part that exists, walking up from dir, decides.
func unmade(dir string) error {
	for path := filepath.Clean(dir); ; {
		info, err := os.Stat(path)
		if err == nil {
			if info.IsDir() {
				return nil
			}
			return &fs.PathError{Op: "mkdir", Path: path, Err: syscall.ENOTDIR}
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

// shareMade applies group-shared permissions and any parent setgid bit to directories created inside a package-managed home.
func shareMade(h home.Home, dir string) error {
	if !strings.HasPrefix(h.Kept, managedKeptPrefix) || runtime.GOOS == "windows" {
		return nil
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return err
	}
	mode := h.Made
	if mode == 0 {
		mode = 0o770
	}
	if parent, err := os.Stat(filepath.Dir(dir)); err == nil && parent.Mode()&fs.ModeSetgid != 0 {
		mode |= fs.ModeSetgid
	}
	kept := fs.ModePerm | fs.ModeSetgid
	if info.Mode()&kept == mode&kept {
		return nil
	}
	if err := os.Chmod(dir, mode); err != nil {
		if mode&fs.ModeSetgid == 0 || os.Chmod(dir, mode&^fs.ModeSetgid) != nil {
			return err
		}
	}
	return nil
}

// ensureManaged creates the folders of dir below the existing package-managed root group-shared. With making false it checks the same
// and stops at the first missing folder, creating nothing.
func ensureManaged(root, dir, manager string, mode fs.FileMode, found []string, making bool) error {
	if mode == 0 {
		mode = 0o770
	}
	cleanRoot := filepath.Clean(root)
	cleanDir := filepath.Clean(dir)
	info, err := os.Stat(cleanRoot)
	switch {
	case err != nil && errors.Is(err, fs.ErrNotExist):
		return &StorageError{
			Path:  cleanRoot,
			Links: found,
			Err:   fmt.Errorf("%s does not exist. %s creates it; run its activation again", cleanRoot, manager),
		}
	case err != nil:
		return &StorageError{Path: cleanRoot, Links: found, Err: err}
	case !info.IsDir():
		return &StorageError{Path: cleanRoot, Links: found, Err: fmt.Errorf("%s is not a directory", cleanRoot)}
	}
	rel, err := filepath.Rel(cleanRoot, cleanDir)
	if err != nil || !filepath.IsLocal(rel) {
		return &StorageError{Path: cleanDir, Links: found, Err: fmt.Errorf("%s is outside %s", cleanDir, cleanRoot)}
	}
	if rel == "." {
		return nil
	}
	cur := cleanRoot
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		parent := cur
		cur = filepath.Join(cur, part)
		if _, lerr := os.Lstat(cur); lerr == nil {
			sinfo, serr := os.Stat(cur)
			if serr != nil {
				return &StorageError{Path: cur, Links: found, Err: serr}
			}
			if !sinfo.IsDir() {
				return &StorageError{Path: cur, Links: found, Err: fmt.Errorf("%s is not a directory", cur)}
			}
			continue
		} else if !errors.Is(lerr, fs.ErrNotExist) {
			return &StorageError{Path: cur, Links: found, Err: lerr}
		}
		if !making {
			return nil
		}
		if merr := os.Mkdir(cur, mode); merr != nil {
			if errors.Is(merr, fs.ErrExist) {
				sinfo, serr := os.Stat(cur)
				if serr == nil && sinfo.IsDir() {
					continue
				}
			}
			return &StorageError{Path: cur, Links: found, Err: merr}
		}
		if runtime.GOOS != "windows" {
			targetMode := mode
			if pinfo, perr := os.Stat(parent); perr == nil && pinfo.Mode()&fs.ModeSetgid != 0 {
				targetMode |= fs.ModeSetgid
			}
			if cerr := os.Chmod(cur, targetMode); cerr != nil {
				if targetMode&fs.ModeSetgid == 0 || os.Chmod(cur, targetMode&^fs.ModeSetgid) != nil {
					return &StorageError{Path: cur, Links: found, Err: cerr}
				}
			}
		}
	}
	return nil
}
