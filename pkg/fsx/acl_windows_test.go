//go:build windows

package fsx

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// makeWideDir creates a directory granting BUILTIN\Users Modify access with object and container inheritance.
func makeWideDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "wide")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatal(err)
	}
	setDirEntries(t, dir, []aclEntry{{
		sid:     users,
		rights:  windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.FILE_GENERIC_EXECUTE | windows.DELETE,
		inherit: windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
	}})
	return dir
}

type aclEntry struct {
	sid     *windows.SID
	rights  windows.ACCESS_MASK
	inherit uint32
}

// setDirEntries applies a protected DACL granting current user, Administrators, SYSTEM full control plus extra entries.
func setDirEntries(t *testing.T, dir string, extra []aclEntry) {
	t.Helper()
	user, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	var entries []windows.EXPLICIT_ACCESS
	add := func(sid *windows.SID, rights windows.ACCESS_MASK, inherit uint32) {
		pinner.Pin(sid)
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: rights,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       inherit,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	for _, sid := range []*windows.SID{user, admins, system} {
		add(sid, windows.GENERIC_ALL, windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT)
	}
	for _, e := range extra {
		add(e.sid, e.rights, e.inherit)
	}
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if noSecuritySupport(err) {
		t.Skipf("volume does not support Windows ACLs: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func readFileDACL(t *testing.T, path string) (*windows.SECURITY_DESCRIPTOR, *windows.ACL, bool) {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if noSecuritySupport(err) {
		t.Skipf("volume does not support Windows ACLs: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	ctrl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	return sd, dacl, ctrl&windows.SE_DACL_PROTECTED != 0
}

func hasBroadGroupACE(t *testing.T, dacl *windows.ACL) bool {
	t.Helper()
	if dacl == nil {
		return true
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			continue
		}
		sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
		if broadSID(sid) {
			return true
		}
	}
	return false
}

func TestWriteOwnerOnlyIgnoresTheFoldersAccessList(t *testing.T) {
	wide := makeWideDir(t)
	secret := filepath.Join(wide, "secret")
	if err := Write(secret, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(secret); err != nil || who != "" {
		t.Fatalf("Writers(secret) = (%q, %v), want (\"\", nil)", who, err)
	}
	_, dacl, protected := readFileDACL(t, secret)
	if !protected {
		t.Fatal("secret file DACL is not protected")
	}
	if hasBroadGroupACE(t, dacl) {
		t.Fatal("secret file DACL contains a broad group ACE")
	}

	// Keep over an existing file with the wide inherited list tightens it as well.
	existing := filepath.Join(wide, "existing")
	if err := os.WriteFile(existing, []byte("before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Keep(existing, []byte("after"), 0o600, false); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(existing); err != nil || who != "" {
		t.Fatalf("Writers(existing after Keep) = (%q, %v), want (\"\", nil)", who, err)
	}
	_, dacl, protected = readFileDACL(t, existing)
	if !protected || hasBroadGroupACE(t, dacl) {
		t.Fatalf("existing file after Keep: protected=%v broad=%v, want protected and no broad group", protected, hasBroadGroupACE(t, dacl))
	}
}

func TestWriteReadableKeepsReadingAndDropsWriting(t *testing.T) {
	wide := makeWideDir(t)
	path := filepath.Join(wide, "readable")
	if err := Write(path, []byte("public-read"), 0o644); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(path); err != nil || who != "" {
		t.Fatalf("Writers(readable) = (%q, %v), want (\"\", nil)", who, err)
	}
	_, dacl, _ := readFileDACL(t, path)
	if !daclBroadlyRead(dacl) {
		t.Fatal("readable file lost broad read access")
	}
}

func TestWriteReadableLeavesAPrivateFolderAlone(t *testing.T) {
	priv := filepath.Join(t.TempDir(), "private")
	if err := os.MkdirAll(priv, 0o700); err != nil {
		t.Fatal(err)
	}
	setDirEntries(t, priv, nil)
	path := filepath.Join(priv, "note")
	if err := Write(path, []byte("private"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, dacl, protected := readFileDACL(t, path)
	if protected {
		t.Fatal("readable file in private folder became protected instead of staying inherited")
	}
	if hasBroadGroupACE(t, dacl) {
		t.Fatal("readable file in private folder gained a broad group ACE")
	}
}

func TestWriteReadableNeverWidens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "single-sharer")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	extra, err := windows.StringToSid("S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	setDirEntries(t, dir, []aclEntry{{
		sid:     extra,
		rights:  windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.DELETE,
		inherit: windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
	}})
	path := filepath.Join(dir, "file")
	if err := Write(path, []byte("narrow"), 0o644); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(path); err != nil || who != "" {
		t.Fatalf("Writers(file) = (%q, %v), want (\"\", nil)", who, err)
	}
	_, dacl, _ := readFileDACL(t, path)
	if hasBroadGroupACE(t, dacl) {
		t.Fatal("Write(..., 0644) widened access to a broad group")
	}
}

func TestRestrictIsDoneBeforeData(t *testing.T) {
	wide := makeWideDir(t)
	f, err := os.CreateTemp(wide, "fresh-*")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := Restrict(f, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() != 0 {
		t.Fatalf("expected empty file before writing data, got size=%d err=%v", info.Size(), err)
	}
	if who, err := Writers(f.Name()); err != nil || who != "" {
		t.Fatalf("Writers(restricted empty file) = (%q, %v), want (\"\", nil)", who, err)
	}
}

func TestMakeUserDirProtectsWhatItCreates(t *testing.T) {
	wide := makeWideDir(t)
	a := filepath.Join(wide, "a")
	b := filepath.Join(a, "b")
	if err := MakeUserDir(b, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{a, b} {
		_, dacl, protected := readFileDACL(t, dir)
		if !protected || hasBroadGroupACE(t, dacl) {
			t.Fatalf("%s: protected=%v broad=%v, want protected without broad group", dir, protected, hasBroadGroupACE(t, dacl))
		}
	}
	child := filepath.Join(b, "inside.txt")
	if err := os.WriteFile(child, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(child); err != nil || who != "" {
		t.Fatalf("Writers(child inside MakeUserDir) = (%q, %v), want (\"\", nil)", who, err)
	}
	if who, err := Writers(wide); err != nil || who == "" {
		t.Fatalf("parent wide folder lost its writer list: (%q, %v)", who, err)
	}
	// Calling MakeUserDir again on an existing folder leaves it intact.
	if err := MakeUserDir(b, 0o700); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(b); err != nil || who != "" {
		t.Fatalf("second MakeUserDir changed writers on %s: (%q, %v)", b, who, err)
	}
	// Mode 0755 keeps the inherited access list.
	openDir := filepath.Join(wide, "open")
	if err := MakeUserDir(openDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if who, err := Writers(openDir); err != nil || who == "" {
		t.Fatalf("MakeUserDir(..., 0755) stripped inherited access list: (%q, %v)", who, err)
	}
}

func TestWritersReportsForeignOwner(t *testing.T) {
	self, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	other, err := windows.StringToSid("S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	dacl, pinner, err := protectedACL(false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer pinner.Unpin()

	sd, err := windows.NewSecurityDescriptor()
	if err != nil {
		t.Fatal(err)
	}
	if err := sd.SetDACL(dacl, true, false); err != nil {
		t.Fatal(err)
	}
	if err := sd.SetOwner(other, false); err != nil {
		t.Fatal(err)
	}
	want := describeSID(other)
	if who, err := sdOtherWriter(sd, self); err != nil || who != want {
		t.Fatalf("sdOtherWriter(foreign owner) = (%q, %v), want (%q, nil)", who, err, want)
	}

	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	installer, err := windows.StringToSid(trustedInstallerSIDString)
	if err != nil {
		t.Fatal(err)
	}
	for _, allowed := range []*windows.SID{self, admins, system, installer} {
		if err := sd.SetOwner(allowed, false); err != nil {
			t.Fatal(err)
		}
		if who, err := sdOtherWriter(sd, self); err != nil || who != "" {
			t.Fatalf("sdOtherWriter(allowed owner %s) = (%q, %v), want (\"\", nil)", allowed, who, err)
		}
	}

	// Also verify Writers against a real file if this process holds privilege to change ownership.
	path := filepath.Join(t.TempDir(), "owned-by-other.exe")
	if err := Write(path, []byte("binary"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, other, nil, nil, nil); err == nil {
		defer windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION, self, nil, nil, nil)
		if who, err := Writers(path); err != nil || who != want {
			t.Fatalf("Writers(file owned by other) = (%q, %v), want (%q, nil)", who, err, want)
		}
	}
}
