//go:build windows

package fsx

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileAllAccess is the Windows access mask for full file or directory control.
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1FF

// Elevated reports whether the current process has an elevated administrator token.
func Elevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// tokenUser returns the SID of the user running the current process.
func tokenUser() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

// openEntry opens path directly without following symlinks or junctions.
func openEntry(path string, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// finalPath returns the resolved path for an open handle with any \\?\ prefix removed.
func finalPath(h windows.Handle) (string, error) {
	n := uint32(windows.MAX_PATH)
	for {
		buf := make([]uint16, n)
		got, err := windows.GetFinalPathNameByHandle(h, &buf[0], n, 0)
		if err != nil {
			return "", err
		}
		if got < n {
			final := windows.UTF16ToString(buf[:got])
			if strings.HasPrefix(final, `\\?\UNC\`) {
				return `\\` + final[len(`\\?\UNC\`):], nil
			}
			return strings.TrimPrefix(final, `\\?\`), nil
		}
		n = got
	}
}

// holds reports whether dacl grants user full access to the entry (and object/container inheritance for directories).
// A nil DACL permits all access.
func holds(dacl *windows.ACL, user *windows.SID, dir bool) (bool, error) {
	if dacl == nil {
		return true, nil
	}
	inherit := uint8(0)
	if dir {
		inherit = windows.OBJECT_INHERIT_ACE | windows.CONTAINER_INHERIT_ACE
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false, err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 ||
			ace.Header.AceFlags&inherit != inherit {
			continue
		}
		mask := uint32(ace.Mask)
		if (mask&fileAllAccess == fileAllAccess || mask&windows.GENERIC_ALL != 0) && (*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(user) {
			return true, nil
		}
	}
	return false, nil
}

// look inspects a single path and returns its Seen metadata, recording any error in Problem.
func look(path string, user *windows.SID) Seen {
	seen := Seen{Path: path}
	h, err := openEntry(path, windows.READ_CONTROL|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		seen.Problem = err.Error()
		if info, lerr := os.Lstat(path); lerr == nil {
			seen.Dir, seen.Reparse = info.IsDir(), info.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0
		}
		return seen
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		seen.Problem = err.Error()
		return seen
	}
	seen.Dir = info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	seen.Reparse = info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0
	seen.Names = int(info.NumberOfLinks)
	if final, err := finalPath(h); err == nil {
		seen.Final = final
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		seen.Problem = err.Error()
		return seen
	}
	dacl, _, err := sd.DACL()
	if errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) {
		seen.Granted = true
		return seen
	}
	if err != nil {
		seen.Problem = err.Error()
		return seen
	}
	if seen.Granted, err = holds(dacl, user, seen.Dir); err != nil {
		seen.Problem = err.Error()
	}
	return seen
}

// Survey walks root without traversing reparse points, inspecting up to most entries (unlimited if most <= 0).
// It returns the resolved root path and the inspected entries.
func Survey(root string, most int) (string, []Seen, error) {
	user, err := tokenUser()
	if err != nil {
		return "", nil, err
	}
	root = filepath.Clean(root)
	real := root
	if h, err := openEntry(root, windows.FILE_READ_ATTRIBUTES); err == nil {
		if final, err := finalPath(h); err == nil {
			real = final
		}
		windows.CloseHandle(h)
	}
	var seen []Seen
	stack := []string{root}
	for len(stack) > 0 && (most <= 0 || len(seen) < most) {
		dir := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		entry := look(dir, user)
		seen = append(seen, entry)
		if !entry.Dir || entry.Reparse {
			continue
		}
		children, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, child := range children {
			path := filepath.Join(dir, child.Name())
			if child.IsDir() && child.Type()&fs.ModeSymlink == 0 {
				stack = append(stack, path)
				continue
			}
			if most > 0 && len(seen) >= most {
				break
			}
			seen = append(seen, look(path, user))
		}
	}
	return real, seen, nil
}

// give grants user full control of path (inheritable for directories) without following reparse points.
// It preserves existing ACEs, skips entries user already controls, and falls back to icacls when direct DACL writes fail on unbounded paths.
func give(path string, dir, bounded bool, expected string, user *windows.SID) error {
	h, err := openEntry(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	dir = info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	switch {
	case info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0:
		return fmt.Errorf("%s is a reparse point (symlink or junction) and cannot be granted access directly.", path)
	case !dir && info.NumberOfLinks > 1:
		return fmt.Errorf("%s has %d hard links that may extend outside the target directory.", path, info.NumberOfLinks)
	}
	if expected != "" {
		final, err := finalPath(h)
		if err != nil {
			return err
		}
		if !samePath(final, expected) {
			return fmt.Errorf("%s resolves to %s instead of %s.", path, final, expected)
		}
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return err
	}
	dacl, _, err := sd.DACL()
	switch {
	case errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND):
		return nil
	case err != nil:
		return err
	}
	if held, err := holds(dacl, user, dir); err != nil || held {
		return err
	}
	inheritance := uint32(windows.NO_INHERITANCE)
	if dir {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(user)
	acl, err := windows.ACLFromEntries([]windows.EXPLICIT_ACCESS{{AccessPermissions: fileAllAccess, AccessMode: windows.GRANT_ACCESS,
		Inheritance: inheritance, Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_USER,
			TrusteeValue: windows.TrusteeValueFromSID(user)}}}, dacl)
	if err == nil {
		err = writeDACL(h, "", acl, windows.DACL_SECURITY_INFORMATION)
	}
	if err == nil || bounded {
		return err
	}
	return icacls(path, dir, user)
}

// icacls grants user full control on path without following symlinks (/L).
// Callers must only invoke this on unbounded directories that contain no descendant reparse points.
func icacls(path string, dir bool, user *windows.SID) error {
	program, err := exec.LookPath("icacls")
	if err != nil {
		return err
	}
	grant := "*" + user.String() + ":F"
	if dir {
		grant = "*" + user.String() + ":(OI)(CI)F"
	}
	out, err := exec.Command(program, path, "/grant", grant, "/Q", "/L").CombinedOutput()
	if err != nil {
		return fmt.Errorf("icacls failed for %s: %s", path, strings.TrimSpace(string(out)))
	}
	return nil
}

// writeDACL applies a DACL either to an open handle (without propagation) or by path (propagating inheritance).
func writeDACL(h windows.Handle, path string, dacl *windows.ACL, what windows.SECURITY_INFORMATION) error {
	if h != 0 {
		return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, what, nil, nil, dacl, nil)
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, what, nil, nil, dacl, nil)
}

// Give grants the current user full control of path when running elevated.
func Give(path string) error {
	if !Elevated() {
		return nil
	}
	user, err := tokenUser()
	if err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	return give(path, info.IsDir(), true, "", user)
}

// MakeUserDir creates path and missing parent directories, granting the current user full control
// when running elevated. Newly created directories with restricted modes (no group or other bits)
// get an inheritable ACL limited to this account, Administrators, and SYSTEM so they do not inherit
// overly broad permissions from parents like ProgramData or secondary drives. Existing directories
// keep their current ACLs.
func MakeUserDir(path string, mode os.FileMode) error {
	var made []string
	for probe := filepath.Clean(path); !Lexists(probe) && filepath.Dir(probe) != probe; probe = filepath.Dir(probe) {
		made = append(made, probe)
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
	}
	if mode.Perm()&0o077 == 0 {
		for i := len(made) - 1; i >= 0; i-- {
			if err := tightenDir(made[i]); err != nil {
				return err
			}
		}
	}
	if len(made) == 0 || !Elevated() {
		return nil
	}
	user, err := tokenUser()
	if err != nil {
		return err
	}
	for i := len(made) - 1; i >= 0; i-- {
		if err := give(made[i], true, true, "", user); err != nil {
			return err
		}
	}
	return nil
}

// RepairTree inspects root and grants the current user full control over entries lacking it, skipping reparse points.
// If any grant returns access denied in an unelevated process, it returns partial results with ErrNotElevated.
func RepairTree(root string) (Repair, error) {
	user, err := tokenUser()
	if err != nil {
		return Repair{}, err
	}
	real, seen, err := Survey(root, 0)
	if err != nil {
		return Repair{}, err
	}
	repair := Plan(root, real, seen)
	rel := func(path string) string {
		part, err := filepath.Rel(root, path)
		if err != nil {
			return ""
		}
		return filepath.Join(real, part)
	}
	denied := false
	for _, g := range repair.Grants {
		if err := give(g.Path, g.Dir, g.Bounded, rel(g.Path), user); err != nil {
			denied = denied || errors.Is(err, windows.ERROR_ACCESS_DENIED)
			repair.Failed = append(repair.Failed, Skip{Path: g.Path, Why: err.Error()})
			continue
		}
		repair.Granted++
	}
	if denied && !Elevated() {
		return repair, ErrNotElevated
	}
	return repair, nil
}

// Protect sets a protected DACL on path granting full control to the current user, Administrators, and SYSTEM.
// When readable is true, Users also receive read and execute access; directories propagate inheritance to descendants.
func Protect(path string, dir, readable bool) error {
	acl, pinner, err := protectedACL(dir, readable)
	if err != nil {
		return err
	}
	defer pinner.Unpin()
	return writeDACL(0, path, acl, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION)
}

// tightenHandle checks that h refers to a regular file (not a directory, reparse point, or device)
// and applies a protected DACL granting access only to the current user, Administrators, and SYSTEM.
// Volumes without DACL support return nil.
func tightenHandle(h windows.Handle, path string) error {
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_DEVICE) != 0 {
		return &UnsafeFileError{Path: path}
	}
	acl, pinner, err := protectedACL(false, false)
	if err != nil {
		return err
	}
	defer pinner.Unpin()
	err = writeDACL(h, "", acl, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if noSecuritySupport(err) {
		return nil
	}
	return err
}

// tightenDir applies an inheritable protected DACL to the directory at path without traversing reparse points,
// granting access only to the current user, Administrators, and SYSTEM. Volumes without DACL support return nil.
func tightenDir(path string) error {
	h, err := openEntry(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		if noSecuritySupport(err) {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 ||
		info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
		return &UnsafeFileError{Path: path}
	}
	acl, pinner, err := protectedACL(true, false)
	if err != nil {
		return err
	}
	defer pinner.Unpin()
	err = writeDACL(h, "", acl, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if noSecuritySupport(err) {
		return nil
	}
	return err
}

// TightenFile applies a protected DACL to the regular file at path without traversing reparse points,
// granting access only to the current user, Administrators, and SYSTEM. Directories, reparse points,
// and device files are refused with UnsafeFileError. Volumes without DACL support return nil.
func TightenFile(path string) error {
	h, err := openEntry(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		if noSecuritySupport(err) {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(h)
	return tightenHandle(h, path)
}

var reopenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// reopenEntry reopens an already-open file handle with the requested access rights directly from the kernel handle,
// avoiding any path lookup or reparse-point traversal.
func reopenEntry(f *os.File, access uint32) (windows.Handle, error) {
	if err := reopenFile.Find(); err != nil {
		return 0, err
	}
	r1, _, err := reopenFile.Call(
		f.Fd(),
		uintptr(access),
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
		0,
	)
	runtime.KeepAlive(f)
	h := windows.Handle(r1)
	if h == windows.InvalidHandle || h == 0 {
		if err != nil && err != windows.ERROR_SUCCESS {
			return 0, err
		}
		return 0, windows.ERROR_INVALID_HANDLE
	}
	return h, nil
}

// Restrict applies a Windows DACL matching perm directly to the open file handle f before data is written.
// Because newly created files inherit their parent folder's DACL and os.Chmod does not modify ACLs on Windows,
// files under shared drives or ProgramData could otherwise remain accessible to other local users.
//
// Permissions with no group or other bits (perm&0o077 == 0) restrict access to the current user, Administrators,
// and SYSTEM. Permissions disallowing group/other writes (perm&0o022 == 0) strip other writers if present and
// keep read access for Users only when perm allows reading and the inherited DACL already granted broad read access.
// All security queries and updates operate on the handle itself so reparse points cannot be traversed.
// Volumes without DACL support return nil.
func Restrict(f *os.File, perm os.FileMode) error {
	if f == nil || (perm&0o077 != 0 && perm&0o022 != 0) {
		return nil
	}
	h, err := reopenEntry(f, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		if noSecuritySupport(err) {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(h)
	var info windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &info); err != nil {
		return err
	}
	if info.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DEVICE) != 0 {
		return &UnsafeFileError{Path: f.Name()}
	}
	dir := info.FileAttributes&windows.FILE_ATTRIBUTE_DIRECTORY != 0
	readable := false
	if perm&0o077 != 0 {
		sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT,
			windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if noSecuritySupport(err) {
			return nil
		}
		if err != nil {
			return err
		}
		dacl, _, err := sd.DACL()
		if noSecuritySupport(err) {
			return nil
		}
		if err != nil {
			return err
		}
		self, err := tokenUser()
		if err != nil {
			return err
		}
		who, err := daclOtherWriter(dacl, self)
		if err != nil {
			return err
		}
		if who == "" {
			return nil
		}
		readable = perm&0o044 != 0 && daclBroadlyRead(dacl)
	}
	acl, pinner, err := protectedACL(dir, readable)
	if err != nil {
		return err
	}
	defer pinner.Unpin()
	err = writeDACL(h, "", acl, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION)
	if noSecuritySupport(err) {
		return nil
	}
	return err
}

// noSecuritySupport reports whether err indicates a filesystem that does not store per-object Windows DACLs (for example FAT32 or exFAT).
func noSecuritySupport(err error) bool {
	return errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND) ||
		errors.Is(err, windows.ERROR_INVALID_FUNCTION) ||
		errors.Is(err, windows.ERROR_NOT_SUPPORTED)
}

// protectedACL builds an explicit DACL for the current user, Administrators, and SYSTEM (plus read/execute for Users when readable).
func protectedACL(dir, readable bool) (*windows.ACL, *runtime.Pinner, error) {
	inheritance := uint32(windows.NO_INHERITANCE)
	if dir {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	user, err := tokenUser()
	if err != nil {
		return nil, nil, err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return nil, nil, err
	}
	machine, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return nil, nil, err
	}
	pinner := new(runtime.Pinner)
	var entries []windows.EXPLICIT_ACCESS
	for _, sid := range []*windows.SID{user, admins, machine} {
		pinner.Pin(sid)
		entries = append(entries, windows.EXPLICIT_ACCESS{AccessPermissions: windows.GENERIC_ALL, AccessMode: windows.SET_ACCESS,
			Inheritance: inheritance, Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID, TrusteeType: windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid)}})
	}
	if readable {
		users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
		if err != nil {
			pinner.Unpin()
			return nil, nil, err
		}
		pinner.Pin(users)
		entries = append(entries, windows.EXPLICIT_ACCESS{AccessPermissions: windows.GENERIC_READ | windows.GENERIC_EXECUTE,
			AccessMode: windows.SET_ACCESS, Inheritance: inheritance, Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID,
				TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(users)}})
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		pinner.Unpin()
		return nil, nil, err
	}
	return acl, pinner, nil
}
