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

// Every right on a file or folder, as Windows names FILE_ALL_ACCESS: what the user is given back
const fileAllAccess = windows.STANDARD_RIGHTS_REQUIRED | windows.SYNCHRONIZE | 0x1FF

// Whether this process runs elevated: an administrator's token with its rights in force, as an update run as administrator has
func Elevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// The user of this process, as its token names it
func tokenUser() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, err
	}
	return user.User.Sid, nil
}

// Opens the entry itself for the rights, never what a link or a junction at it names
func openEntry(path string, access uint32) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, err
	}
	return windows.CreateFile(name, access, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
}

// Where the system says the open entry is, every link on its way followed, without the \\?\ it writes before it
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

// Whether the access list gives the user every right on the entry, and for a folder on what comes to be in it: an allowing entry of the
// user, not only for what is inside, inherited by files and folders for a folder. No list at all lets anyone do anything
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

// What the repair sees of one entry: what it is, its names, where the system places it and whether the user already holds it. Why it
// could not be looked at when it could not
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

// Looks at the tree at the root as its repair needs, never entering a link or a junction, at most the count of entries given, none for no
// bound: its own place as the system names it, and what was seen of each entry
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

// Gives the user full control of the entry, inherited by what comes to be in a folder, through the entry itself: refused for a link or a
// junction, a file of other names, or one the system places elsewhere than expected (empty expects nothing). Nothing for an entry the
// user holds already. The access list keeps every entry it had and its inheritance. Only the user's grant is added, never one to anyone
// else. Where Windows refuses the native write, icacls makes the same grant, for an entry with no link below it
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
		return fmt.Errorf("%s is a link, a junction or another reparse point, which nothing is granted through.", path)
	case !dir && info.NumberOfLinks > 1:
		return fmt.Errorf("%s is a file of %d names, whose others may be outside the folder.", path, info.NumberOfLinks)
	}
	if expected != "" {
		final, err := finalPath(h)
		if err != nil {
			return err
		}
		if !samePath(final, expected) {
			return fmt.Errorf("%s is placed at %s by the system, not at %s.", path, final, expected)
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

// Makes the grant through icacls, which Windows carries down a folder's tree: never for a folder holding a link below it, which the caller
// knows, and of the entry itself, not what a link at it names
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
		return fmt.Errorf("icacls did not grant %s: %s", path, strings.TrimSpace(string(out)))
	}
	return nil
}

// Writes the access list of the entry, through its open handle, which the system never carries to what is in a folder, or by its path,
// which it carries down the tree as the inheritance of the list says: the one place icebath writes who may use a file or folder
func writeDACL(h windows.Handle, path string, dacl *windows.ACL, what windows.SECURITY_INFORMATION) error {
	if h != 0 {
		return windows.SetSecurityInfo(h, windows.SE_FILE_OBJECT, what, nil, nil, dacl, nil)
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, what, nil, nil, dacl, nil)
}

// Gives the user of this process back the entry an elevated run left to the administrators, as give does, inherited by what comes to be in
// a folder. Nothing where the process is not elevated or the user holds it already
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

// Makes the folder and those missing above it with the mode, each given to the user of this process when it runs elevated, so the same user
// unelevated can still use them
func MakeUserDir(path string, mode os.FileMode) error {
	var made []string
	for probe := filepath.Clean(path); !Lexists(probe) && filepath.Dir(probe) != probe; probe = filepath.Dir(probe) {
		made = append(made, probe)
	}
	if err := os.MkdirAll(path, mode); err != nil {
		return err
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

// Gives the user of this process back every entry of the tree an elevated run left to the administrators, as Plan plans it, never through a
// link or a junction. Not elevated, what the administrators hold can't be given: ErrNotElevated with what was done of the rest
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

// Gives the file or folder an access list of its own that inherits nothing: its owner, the administrators and the system may do anything
// with it, nobody else anything, every user of this computer still reading and running it when readable. For a folder what is in it the
// same, carried down its tree
func Protect(path string, dir, readable bool) error {
	inheritance := uint32(windows.NO_INHERITANCE)
	if dir {
		inheritance = windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT
	}
	user, err := tokenUser()
	if err != nil {
		return err
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return err
	}
	machine, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		return err
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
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
			return err
		}
		pinner.Pin(users)
		entries = append(entries, windows.EXPLICIT_ACCESS{AccessPermissions: windows.GENERIC_READ | windows.GENERIC_EXECUTE,
			AccessMode: windows.SET_ACCESS, Inheritance: inheritance, Trustee: windows.TRUSTEE{TrusteeForm: windows.TRUSTEE_IS_SID,
				TrusteeType: windows.TRUSTEE_IS_WELL_KNOWN_GROUP, TrusteeValue: windows.TrusteeValueFromSID(users)}})
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		return err
	}
	return writeDACL(0, path, acl, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION)
}
