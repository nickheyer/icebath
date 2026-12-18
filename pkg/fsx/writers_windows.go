//go:build windows

package fsx

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// fileDeleteChild is FILE_DELETE_CHILD, the right to delete any entry of a folder.
const fileDeleteChild = 0x40

// trustedInstallerSIDString is the deterministic service SID for NT SERVICE\TrustedInstaller across all Windows installations.
const trustedInstallerSIDString = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"

// writeRights are the access mask bits that let a holder create, change or delete entries, or take control of the object.
const writeRights = windows.FILE_WRITE_DATA | windows.FILE_APPEND_DATA | fileDeleteChild | windows.GENERIC_WRITE | windows.GENERIC_ALL |
	windows.WRITE_DAC | windows.WRITE_OWNER | windows.DELETE

// broad lists the well-known groups that stand for accounts other than this one and the system's administrators.
var broad = []struct {
	kind windows.WELL_KNOWN_SID_TYPE
	who  string
}{
	{windows.WinWorldSid, "everyone"},
	{windows.WinAuthenticatedUserSid, "any authenticated user on this computer"},
	{windows.WinBuiltinUsersSid, "any user on this computer"},
	{windows.WinInteractiveSid, "anyone signed in at this computer"},
	{windows.WinBuiltinGuestsSid, "guest accounts on this computer"},
	{windows.WinAnonymousSid, "anonymous users"},
}

// Writers reports who besides this account and administrators can modify path: a foreign owner who can
// rewrite the access list, the first broad group or non-admin principal granted write access, or everyone
// when no access list exists. Returns "" when nobody else has write access.
func Writers(path string) (string, error) {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if noSecuritySupport(err) {
		return "everyone", nil
	}
	if err != nil {
		return "", err
	}
	self, err := tokenUser()
	if err != nil {
		return "", err
	}
	return sdOtherWriter(sd, self)
}

// sdOtherWriter inspects sd's DACL and owner and returns the first non-admin, non-self principal who can modify the object.
func sdOtherWriter(sd *windows.SECURITY_DESCRIPTOR, self *windows.SID) (string, error) {
	dacl, _, err := sd.DACL()
	if noSecuritySupport(err) {
		return "everyone", nil
	}
	if err != nil {
		return "", err
	}
	if dacl == nil {
		return "everyone", nil
	}
	owner, _, err := sd.Owner()
	if err != nil {
		if !noSecuritySupport(err) {
			return "", err
		}
	} else if owner != nil {
		installer, _ := windows.StringToSid(trustedInstallerSIDString)
		if !allowedOwner(owner, self, installer) {
			return describeSID(owner), nil
		}
	}
	return daclOtherWriter(dacl, self)
}

// allowedOwner reports whether owner is the current user, Administrators, SYSTEM, or TrustedInstaller.
func allowedOwner(owner, self, installer *windows.SID) bool {
	if owner == nil {
		return false
	}
	if self != nil && owner.Equals(self) {
		return true
	}
	if installer != nil && owner.Equals(installer) {
		return true
	}
	return owner.IsWellKnown(windows.WinLocalSystemSid) ||
		owner.IsWellKnown(windows.WinBuiltinAdministratorsSid)
}

// readRights are the access mask bits that let a holder read a file's contents.
const readRights = windows.FILE_READ_DATA | windows.GENERIC_READ | windows.GENERIC_ALL

// broadlyRead reports whether path's DACL grants read access to any broad well-known group.
// Files without a DACL are readable by everyone, while unreadable DACLs return false.
func broadlyRead(path string) bool {
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		return false
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		return noSecuritySupport(err)
	}
	return daclBroadlyRead(dacl)
}

// daclBroadlyRead reports whether dacl grants read access to any broad well-known group.
// A nil DACL grants read access to everyone.
func daclBroadlyRead(dacl *windows.ACL) bool {
	if dacl == nil {
		return true
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(dacl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 ||
			ace.Mask&readRights == 0 {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		for _, group := range broad {
			if sid.IsWellKnown(group.kind) {
				return true
			}
		}
	}
	return false
}

// daclOtherWriter inspects dacl and returns a description of the first non-admin, non-self principal granted writeRights, or "".
func daclOtherWriter(dacl *windows.ACL, self *windows.SID) (string, error) {
	if dacl == nil {
		return "everyone", nil
	}
	broadly, others, err := daclGrants(dacl, self, writeRights)
	switch {
	case err != nil:
		return "", err
	case broadly != "":
		return broadly, nil
	case len(others) > 0:
		return describeSID(others[0]), nil
	}
	return "", nil
}

// allowedWriter reports whether sid represents the current user or a built-in Windows system administrator principal.
func allowedWriter(sid, self, installer *windows.SID) bool {
	if sid == nil {
		return false
	}
	if self != nil && sid.Equals(self) {
		return true
	}
	if installer != nil && sid.Equals(installer) {
		return true
	}
	return sid.IsWellKnown(windows.WinLocalSystemSid) ||
		sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) ||
		sid.IsWellKnown(windows.WinCreatorOwnerSid)
}

// describeSID formats a non-admin writer SID as a human-readable user or group label.
func describeSID(sid *windows.SID) string {
	account, domain, kind, err := sid.LookupAccount("")
	if err != nil || account == "" {
		return "account " + sid.String()
	}
	name := account
	if domain != "" {
		name = domain + `\` + account
	}
	switch kind {
	case windows.SidTypeGroup, windows.SidTypeAlias, windows.SidTypeWellKnownGroup:
		return "members of group " + name
	default:
		return "user " + name
	}
}
