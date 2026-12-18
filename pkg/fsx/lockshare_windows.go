//go:build windows

package fsx

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// addRights are the directory access mask bits allowing creation of new files.
const addRights = windows.FILE_WRITE_DATA | windows.GENERIC_WRITE | windows.GENERIC_ALL

// daclGrants inspects allow entries in dacl granting any bit in rights. broadly returns the first
// matching broad well-known group description (or ""), and others returns deduplicated SIDs
// excluding self, Administrators, SYSTEM, TrustedInstaller, and broad groups.
func daclGrants(dacl *windows.ACL, self *windows.SID, rights uint32) (broadly string, others []*windows.SID, err error) {
	installer, _ := windows.StringToSid(trustedInstallerSIDString)
	var sids []*windows.SID
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return "", nil, err
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 ||
			uint32(ace.Mask)&rights == 0 {
			continue
		}
		sids = append(sids, (*windows.SID)(unsafe.Pointer(&ace.SidStart)))
	}
	for _, group := range broad {
		if broadly == "" && containsSID(sids, func(sid *windows.SID) bool { return sid.IsWellKnown(group.kind) }) {
			broadly = group.who
		}
	}
	for _, sid := range sids {
		if allowedWriter(sid, self, installer) || broadSID(sid) || containsSID(others, sid.Equals) {
			continue
		}
		// Each SID must be copied out of the DACL buffer so it outlives the security descriptor.
		copied, err := sid.Copy()
		if err != nil {
			return "", nil, err
		}
		others = append(others, copied)
	}
	return broadly, others, nil
}

// containsSID reports whether is matches any SID in sids.
func containsSID(sids []*windows.SID, is func(*windows.SID) bool) bool {
	for _, sid := range sids {
		if is(sid) {
			return true
		}
	}
	return false
}

// broadSID reports whether sid matches one of the broad well-known groups (Everyone, Users, etc.).
func broadSID(sid *windows.SID) bool {
	for _, group := range broad {
		if sid.IsWellKnown(group.kind) {
			return true
		}
	}
	return false
}

// sharers returns the non-broad accounts and groups allowed to create files in dir (excluding self,
// Administrators, and SYSTEM). World-writable temp folders are not treated as group-shared, and
// unreadable ACLs return nil.
func sharers(dir string, self *windows.SID) []*windows.SID {
	sd, err := windows.GetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return nil
	}
	dacl, _, err := sd.DACL()
	if err != nil || dacl == nil {
		return nil
	}
	_, others, err := daclGrants(dacl, self, addRights)
	if err != nil {
		return nil
	}
	return others
}

// settleLockACL validates and tightens the DACL on lock file f before writing to it.
// In private directories, only self, Administrators, and SYSTEM may access the lock file.
// In group-shared directories (sharers), those accounts and groups are also granted access so they
// share the same lock file, while broad-group write access is always rejected. Returns UnsafeLockError
// if an overly permissive ACL cannot be updated, and nil on volumes without ACL support.
func settleLockACL(f *os.File, path string) error {
	self, err := tokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.GetSecurityInfo(windows.Handle(f.Fd()), windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	switch {
	case noSecuritySupport(err):
		return nil
	case err != nil:
		return err
	}
	dacl, _, err := sd.DACL()
	switch {
	case errors.Is(err, windows.ERROR_OBJECT_NOT_FOUND):
		return nil
	case err != nil:
		return err
	}
	shared := sharers(filepath.Dir(path), self)
	// A nil DACL grants unrestricted access to everyone.
	if dacl != nil {
		broadly, others, err := daclGrants(dacl, self, writeRights)
		if err != nil {
			return err
		}
		fits := false
		switch {
		case broadly != "":
		case len(shared) == 0:
			fits = len(others) == 0
		case !ownLock(sd, self):
			fits = true
		default:
			fits = !containsSID(others, func(sid *windows.SID) bool { return !containsSID(shared, sid.Equals) }) &&
				!containsSID(shared, func(sid *windows.SID) bool { return !usesLock(dacl, sid) })
		}
		if fits {
			return nil
		}
	}
	if err := setLockACL(f, path, shared); err != nil {
		var unsafe *UnsafeFileError
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.As(err, &unsafe) {
			return &UnsafeLockError{Path: path}
		}
		return err
	}
	return nil
}

// ownLock reports whether sd is owned by self, or by Administrators when running elevated.
func ownLock(sd *windows.SECURITY_DESCRIPTOR, self *windows.SID) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil {
		return false
	}
	return owner.Equals(self) || owner.IsWellKnown(windows.WinBuiltinAdministratorsSid) && Elevated()
}

// usesLock reports whether dacl grants sid both read and write access to the lock file.
func usesLock(dacl *windows.ACL, sid *windows.SID) bool {
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			return false
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 ||
			!(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(sid) {
			continue
		}
		mask := uint32(ace.Mask)
		reads := mask&(windows.GENERIC_ALL|windows.GENERIC_READ) != 0 || mask&windows.FILE_GENERIC_READ == windows.FILE_GENERIC_READ
		writes := mask&(windows.GENERIC_ALL|windows.GENERIC_WRITE) != 0 || mask&windows.FILE_GENERIC_WRITE == windows.FILE_GENERIC_WRITE
		if reads && writes {
			return true
		}
	}
	return false
}

// setLockACL opens path without following reparse points, confirms it refers to the same file as f,
// and writes a protected DACL on that handle granting access to self, Administrators, SYSTEM, and any
// shared SIDs. Returns nil on volumes without ACL support.
func setLockACL(f *os.File, path string, shared []*windows.SID) error {
	var held windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &held); err != nil {
		return err
	}
	h, err := openEntry(path, windows.READ_CONTROL|windows.WRITE_DAC|windows.FILE_READ_ATTRIBUTES)
	if err != nil {
		if noSecuritySupport(err) {
			return nil
		}
		return err
	}
	defer windows.CloseHandle(h)
	var current windows.ByHandleFileInformation
	if err := windows.GetFileInformationByHandle(h, &current); err != nil {
		return err
	}
	if !sameHandleInfo(held, current) {
		return &UnsafeLockError{Path: path}
	}
	if len(shared) == 0 {
		return tightenHandle(h, path)
	}
	if current.FileAttributes&(windows.FILE_ATTRIBUTE_REPARSE_POINT|windows.FILE_ATTRIBUTE_DIRECTORY|windows.FILE_ATTRIBUTE_DEVICE) != 0 {
		return &UnsafeFileError{Path: path}
	}
	acl, pinner, err := lockACL(shared)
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

// lockACL builds a DACL granting full control to self, Administrators, and SYSTEM, plus read,
// write, and delete rights to each SID in shared (matching Unix group-shared lock permissions).
func lockACL(shared []*windows.SID) (*windows.ACL, *runtime.Pinner, error) {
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
	grant := func(sid *windows.SID, rights windows.ACCESS_MASK) {
		pinner.Pin(sid)
		entries = append(entries, windows.EXPLICIT_ACCESS{AccessPermissions: rights, AccessMode: windows.SET_ACCESS,
			Inheritance: windows.NO_INHERITANCE, Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID,
				TrusteeType: windows.TRUSTEE_IS_UNKNOWN, TrusteeValue: windows.TrusteeValueFromSID(sid)}})
	}
	for _, sid := range []*windows.SID{user, admins, machine} {
		grant(sid, windows.GENERIC_ALL)
	}
	for _, sid := range shared {
		grant(sid, windows.GENERIC_READ|windows.GENERIC_WRITE|windows.DELETE)
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		pinner.Unpin()
		return nil, nil, err
	}
	return acl, pinner, nil
}

// foreignHelp formats a ForeignLockError with Windows instructions for inspecting or removing path.
func foreignHelp(path string, held bool) string {
	finding := "Open Resource Monitor (CPU -> Associated Handles) and search for the file name to find the process"
	if held {
		return "Cannot write lock file " + path + " because it is held by a running process under another account or as administrator. " +
			finding + ", stop it, and try again."
	}
	return "Lock file " + path + " belongs to another account, so icebath cannot verify whether a process still holds it. " +
		finding + ". If no process is listed, remove the file from an administrator command prompt with `del \"" + path +
		"\"` and try again."
}
