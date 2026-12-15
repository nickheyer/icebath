//go:build windows

package fsx

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// Junction creates a Windows directory junction at pointing to target. Unlike symlinks, junctions
// do not require elevated privileges. at must not already exist, and target must be a local
// directory (UNC network shares return errors.ErrUnsupported).
//
// Junctions store absolute target paths, so moving or renaming target breaks them until Rejoin
// rewrites them. LinkJunction preserves relative symlink text when used as a symlink fallback.
func Junction(target, at string) error {
	return junction(target, "", at)
}

// LinkJunction creates a directory junction used as a symlink fallback. When text is a relative
// path, it is stored in the junction's PrintName field so Joint can recover it and Rejoin can
// retarget the junction after the enclosing tree moves. target is stored as given so intermediate
// links along it stay active.
func LinkJunction(target, text, at string) error {
	return junction(target, text, at)
}

// junction creates a directory junction at pointing to target, storing relative text in PrintName if given.
func junction(target, text, at string) error {
	full, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	if full = plainPath(full); strings.HasPrefix(full, `\\`) {
		return fmt.Errorf("junction %s: %s is not on a local volume: %w", at, target, errors.ErrUnsupported)
	}
	info, err := os.Stat(full)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return &os.PathError{Op: "junction", Path: target, Err: syscall.ENOTDIR}
	}
	if err := os.Mkdir(at, 0o777); err != nil {
		return err
	}
	if err := mountPoint(at, full, text); err != nil {
		os.Remove(at)
		return &os.PathError{Op: "junction", Path: at, Err: err}
	}
	return nil
}

// plainPath cleans full and strips a non-UNC extended-length prefix (\\?\) while keeping UNC paths intact.
func plainPath(full string) string {
	if rest, ok := strings.CutPrefix(full, `\\?\`); ok && !strings.HasPrefix(strings.ToUpper(rest), `UNC\`) {
		full = rest
	}
	return filepath.Clean(full)
}

// besideText reports whether text is a non-empty relative link target.
func besideText(text string) bool {
	return text != "" && !Rooted(text)
}

// Joint inspects a junction at path, returning its absolute target folder, any relative symlink
// text stored via LinkJunction ("" otherwise), and ok=false if path is not a junction.
func Joint(path string) (folder, text string, ok bool) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return "", "", false
	}
	handle, err := windows.CreateFile(name, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", "", false
	}
	defer windows.CloseHandle(handle)
	buffer := make([]byte, windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var returned uint32
	if err := windows.DeviceIoControl(handle, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &buffer[0], uint32(len(buffer)), &returned,
		nil); err != nil {
		return "", "", false
	}
	// 8-byte reparse header + four uint16 offset/length fields preceding the UTF-16 path buffer.
	const names = 16
	if returned < names || binary.LittleEndian.Uint32(buffer[0:]) != windows.IO_REPARSE_TAG_MOUNT_POINT {
		return "", "", false
	}
	named := func(offset, size uint16) (string, bool) {
		from, to := names+int(offset), names+int(offset)+int(size)
		if to > int(returned) || size%2 != 0 {
			return "", false
		}
		units := make([]uint16, 0, size/2)
		for ; from < to; from += 2 {
			units = append(units, binary.LittleEndian.Uint16(buffer[from:]))
		}
		return windows.UTF16ToString(units), true
	}
	followed, ok := named(binary.LittleEndian.Uint16(buffer[8:]), binary.LittleEndian.Uint16(buffer[10:]))
	if !ok {
		return "", "", false
	}
	shown, _ := named(binary.LittleEndian.Uint16(buffer[12:]), binary.LittleEndian.Uint16(buffer[14:]))
	folder = strings.TrimPrefix(followed, `\??\`)
	// Preserve volume GUID paths for mount points without drive letters.
	if strings.HasPrefix(strings.ToUpper(folder), "VOLUME{") {
		return `\\?\` + folder, "", true
	}
	if !besideText(shown) {
		shown = ""
	}
	return filepath.Clean(folder), shown, true
}

// Rejoin updates junctions under root after a directory move or rename and returns how many were
// updated. Junctions carrying relative link text (LinkJunction) are retargeted lexically from
// their current parent directory without following intermediate links. Plain junctions pointing
// inside was (if non-empty, checked both lexically and resolved) are rewritten to the matching
// subpath under root. Other junctions are left unchanged.
//
// The walk resolves root itself and does not descend into nested junctions or symlinks.
func Rejoin(root, was string) (int, error) {
	root = Resolved(root)
	var old []string
	if was != "" {
		old = append(old, plainPath(was))
		if followed := plainPath(Resolved(was)); !strings.EqualFold(followed, old[0]) {
			old = append(old, followed)
		}
	}
	changed := 0
	var failed []error
	filepath.WalkDir(root, func(at string, entry fs.DirEntry, err error) error {
		if err != nil {
			// Skip directories deleted concurrently during the walk.
			if !errors.Is(err, fs.ErrNotExist) {
				failed = append(failed, err)
			}
			return nil
		}
		if entry.Type()&fs.ModeIrregular == 0 {
			return nil
		}
		folder, text, ok := Joint(at)
		if !ok {
			return nil
		}
		want := ""
		if text != "" {
			want = plainPath(filepath.Join(filepath.Dir(at), filepath.FromSlash(text)))
		}
		for _, before := range old {
			if want != "" || !Within(folder, before) {
				continue
			}
			if rel, err := filepath.Rel(before, folder); err == nil {
				want = filepath.Join(plainPath(root), rel)
			}
		}
		if want == "" {
			return nil
		}
		switch {
		case strings.EqualFold(want, folder):
		case strings.HasPrefix(want, `\\`):
			failed = append(failed, fmt.Errorf("junction %s: %s is not on a local volume: %w", at, want, errors.ErrUnsupported))
		default:
			if err := mountPoint(at, want, text); err != nil {
				failed = append(failed, &os.PathError{Op: "junction", Path: at, Err: err})
				return nil
			}
			changed++
		}
		return nil
	})
	return changed, errors.Join(failed...)
}

// mountPoint sets the mount-point REPARSE_DATA_BUFFER on directory at so it points to full
// (stored as SubstituteName with an NT \??\ prefix). PrintName stores text if it is relative, or
// full otherwise.
func mountPoint(at, full, text string) error {
	followed, err := windows.UTF16FromString(`\??\` + full)
	if err != nil {
		return err
	}
	if !besideText(text) {
		text = full
	}
	shown, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}
	const header, names = 8, 8
	paths := (len(followed) + len(shown)) * 2
	if header+names+paths > windows.MAXIMUM_REPARSE_DATA_BUFFER_SIZE {
		return windows.ERROR_FILENAME_EXCED_RANGE
	}
	buffer := make([]byte, header+names+paths)
	binary.LittleEndian.PutUint32(buffer[0:], windows.IO_REPARSE_TAG_MOUNT_POINT)
	binary.LittleEndian.PutUint16(buffer[4:], uint16(names+paths))
	followedSize, shownSize := (len(followed)-1)*2, (len(shown)-1)*2
	binary.LittleEndian.PutUint16(buffer[8:], 0)
	binary.LittleEndian.PutUint16(buffer[10:], uint16(followedSize))
	binary.LittleEndian.PutUint16(buffer[12:], uint16(followedSize+2))
	binary.LittleEndian.PutUint16(buffer[14:], uint16(shownSize))
	next := header + names
	for _, unit := range followed {
		binary.LittleEndian.PutUint16(buffer[next:], unit)
		next += 2
	}
	for _, unit := range shown {
		binary.LittleEndian.PutUint16(buffer[next:], unit)
		next += 2
	}
	name, err := windows.UTF16PtrFromString(at)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle)
	var returned uint32
	return windows.DeviceIoControl(handle, windows.FSCTL_SET_REPARSE_POINT, &buffer[0], uint32(len(buffer)), nil, 0, &returned, nil)
}
