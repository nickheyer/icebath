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

	"github.com/nickheyer/icebath/v2/internal/profile/home"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const managedKeptPrefix = "the package manager "

// Unavailable storage folder for icebath's settings or profiles, as distinct from invalid settings
type StorageError struct {
	Path  string
	Links []string
	Err   error
}

func (e *StorageError) Error() string {
	var b strings.Builder
	b.WriteString("icebath can't use the folder ")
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
		b.WriteString(" The links on the way: ")
		b.WriteString(strings.Join(e.Links, "; "))
		b.WriteByte('.')
	}
	b.WriteString(" Check the folder, where each link points and that its drive is mounted, and the permissions, then start icebath again. icebath did not replace a link or make what a link points to.")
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

// Every link component from the volume root down to path as "link -> target", and an error naming the first whose target is not a folder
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
				firstErr = fmt.Errorf("%s points to %s, which is not a folder", part, target)
			} else {
				firstErr = fmt.Errorf("%s does not point to a folder", part)
			}
		case serr != nil && errors.Is(serr, fs.ErrNotExist):
			if target != "" {
				firstErr = fmt.Errorf("%s points to %s, which is not there", part, target)
			} else {
				firstErr = fmt.Errorf("%s points to a missing folder", part)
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

// Whether any component from root (included) down to dir is a link, ignoring links above root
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

// Ensures the folder exists without creating any link target; under a package manager, requires the home root to already exist and makes
// missing subfolders group-shared with any parent setgid bit
func (p *Profiles) ensure(dir string, h home.Home) error {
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
		return ensureManaged(root, dir, manager, h.Made, found)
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

// Gives a folder icebath made in a home a package manager keeps the group-shared mode the home makes folders with, and the set-group bit of
// the folder above it, as the umask of the user who made it is not the install's. Nothing for a home whose modes icebath decides or that a
// container, ICEBATH_SKIP_CHMOD or Windows keeps, nothing through a link and nothing for what is no folder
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

func ensureManaged(root, dir, manager string, mode fs.FileMode, found []string) error {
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
			Err:   fmt.Errorf("%s is not there. %s makes it; run its activation again", cleanRoot, manager),
		}
	case err != nil:
		return &StorageError{Path: cleanRoot, Links: found, Err: err}
	case !info.IsDir():
		return &StorageError{Path: cleanRoot, Links: found, Err: fmt.Errorf("%s is not a folder", cleanRoot)}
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
				return &StorageError{Path: cur, Links: found, Err: fmt.Errorf("%s is not a folder", cur)}
			}
			continue
		} else if !errors.Is(lerr, fs.ErrNotExist) {
			return &StorageError{Path: cur, Links: found, Err: lerr}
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
