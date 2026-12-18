//go:build windows

package fsx

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func syntheticExtraSID(t *testing.T) *windows.SID {
	t.Helper()
	sid, err := windows.StringToSid("S-1-5-21-1-2-3-1001")
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

func daclContainsSID(t *testing.T, dacl *windows.ACL, want *windows.SID) bool {
	t.Helper()
	if dacl == nil {
		return false
	}
	for i := uint32(0); i < uint32(dacl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(dacl, i, &ace); err != nil {
			t.Fatal(err)
		}
		if ace.Header.AceType == windows.ACCESS_ALLOWED_ACE_TYPE &&
			(*windows.SID)(unsafe.Pointer(&ace.SidStart)).Equals(want) {
			return true
		}
	}
	return false
}

func setFileACL(t *testing.T, path string, entries []aclEntry) {
	t.Helper()
	var pinner runtime.Pinner
	defer pinner.Unpin()
	var explicit []windows.EXPLICIT_ACCESS
	for _, e := range entries {
		pinner.Pin(e.sid)
		explicit = append(explicit, windows.EXPLICIT_ACCESS{
			AccessPermissions: e.rights,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       e.inherit,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(e.sid),
			},
		})
	}
	acl, err := windows.ACLFromEntries(explicit, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if noSecuritySupport(err) {
		t.Skipf("volume does not support Windows ACLs: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestLockPreservesSharedFolderExtraSID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	extra := syntheticExtraSID(t)
	setDirEntries(t, dir, []aclEntry{{
		sid:     extra,
		rights:  windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.FILE_GENERIC_EXECUTE | windows.DELETE,
		inherit: windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
	}})

	lockPath := filepath.Join(dir, "x.lock")
	release, err := Lock(t.Context(), lockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, dacl, protected := readFileDACL(t, lockPath)
	if !protected {
		t.Fatal("shared lock file DACL is not protected")
	}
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
	for name, sid := range map[string]*windows.SID{"user": user, "admins": admins, "system": system, "extra": extra} {
		if !daclContainsSID(t, dacl, sid) {
			t.Errorf("shared lock file DACL missing %s SID", name)
		}
	}
	if !usesLock(dacl, extra) {
		t.Fatal("usesLock(dacl, extra) = false, want true")
	}
}

func TestLockPreservesContainerInheritOnlySharer(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "container-only")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	extra := syntheticExtraSID(t)
	setDirEntries(t, dir, []aclEntry{{
		sid:     extra,
		rights:  windows.FILE_GENERIC_READ | windows.FILE_GENERIC_WRITE | windows.FILE_GENERIC_EXECUTE | windows.DELETE,
		inherit: windows.CONTAINER_INHERIT_ACE,
	}})

	lockPath := filepath.Join(dir, "x.lock")
	release, err := Lock(t.Context(), lockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, dacl, _ := readFileDACL(t, lockPath)
	if !usesLock(dacl, extra) {
		t.Fatal("lock file in container-inherit-only shared folder did not grant extra SID lock rights")
	}
}

func TestLockStripsBroadGroupWritersInNonSharedFolder(t *testing.T) {
	wide := makeWideDir(t)
	lockPath := filepath.Join(wide, "x.lock")
	release, err := Lock(t.Context(), lockPath, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	_, dacl, _ := readFileDACL(t, lockPath)
	self, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if who, err := daclOtherWriter(dacl, self); err != nil || who != "" {
		t.Fatalf("daclOtherWriter(non-shared lock) = (%q, %v), want (\"\", nil)", who, err)
	}
}

func TestSharersDeduplicatesAndIgnoresBroadGroups(t *testing.T) {
	self, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	extra := syntheticExtraSID(t)

	dupDir := filepath.Join(t.TempDir(), "dup")
	if err := os.MkdirAll(dupDir, 0o755); err != nil {
		t.Fatal(err)
	}
	setDirEntries(t, dupDir, []aclEntry{
		{sid: extra, rights: windows.FILE_WRITE_DATA, inherit: windows.NO_INHERITANCE},
		{sid: extra, rights: windows.GENERIC_WRITE, inherit: windows.CONTAINER_INHERIT_ACE},
	})
	got := sharers(dupDir, self)
	if len(got) != 1 || !got[0].Equals(extra) {
		t.Fatalf("sharers(duplicate entries) = %v, want single entry for %s", got, extra)
	}

	wide := makeWideDir(t)
	if got := sharers(wide, self); len(got) != 0 {
		t.Fatalf("sharers(broad-only folder) = %v, want empty", got)
	}

	if got := sharers(filepath.Join(t.TempDir(), "missing"), self); got != nil {
		t.Fatalf("sharers(missing folder) = %v, want nil", got)
	}
}

func TestDACLOtherWriterOrdering(t *testing.T) {
	self, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	if who, err := daclOtherWriter(nil, self); err != nil || who != "everyone" {
		t.Fatalf("daclOtherWriter(nil) = (%q, %v), want (\"everyone\", nil)", who, err)
	}

	extra := syntheticExtraSID(t)
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "both")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	setDirEntries(t, dir, []aclEntry{
		{sid: extra, rights: windows.GENERIC_WRITE, inherit: windows.NO_INHERITANCE},
		{sid: users, rights: windows.GENERIC_WRITE, inherit: windows.NO_INHERITANCE},
	})
	_, daclBoth, _ := readFileDACL(t, dir)
	if who, err := daclOtherWriter(daclBoth, self); err != nil || who != "any user on this computer" {
		t.Fatalf("daclOtherWriter(broad + extra) = (%q, %v), want broad group wording", who, err)
	}

	extraOnly := filepath.Join(t.TempDir(), "extra")
	if err := os.MkdirAll(extraOnly, 0o755); err != nil {
		t.Fatal(err)
	}
	setDirEntries(t, extraOnly, []aclEntry{
		{sid: extra, rights: windows.GENERIC_WRITE, inherit: windows.NO_INHERITANCE},
	})
	_, daclExtra, _ := readFileDACL(t, extraOnly)
	wantExtra := describeSID(extra)
	if who, err := daclOtherWriter(daclExtra, self); err != nil || who != wantExtra {
		t.Fatalf("daclOtherWriter(extra only) = (%q, %v), want (%q, nil)", who, err, wantExtra)
	}
}

func TestLockRefusesForeignDeniedFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "x.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = TightenFile(lockPath) })
	setFileACL(t, lockPath, []aclEntry{{sid: system, rights: windows.GENERIC_ALL, inherit: windows.NO_INHERITANCE}})

	release, err := Lock(t.Context(), lockPath, 200*time.Millisecond)
	if release != nil {
		release()
	}
	var foreign *ForeignLockError
	if !errors.As(err, &foreign) {
		t.Fatalf("Lock on denied file returned %v, want *ForeignLockError", err)
	}
	if foreign.Held {
		t.Fatal("ForeignLockError.Held = true, want false")
	}
	msg := err.Error()
	if !strings.Contains(msg, "Resource Monitor") || !strings.Contains(msg, `del "`) || strings.Contains(msg, "sudo") {
		t.Fatalf("ForeignLockError wording = %q", msg)
	}
}

func TestLockReplacesReadableUnwritableStaleFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "x.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	user, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = TightenFile(lockPath) })
	setFileACL(t, lockPath, []aclEntry{
		{sid: system, rights: windows.GENERIC_ALL, inherit: windows.NO_INHERITANCE},
		{sid: user, rights: windows.FILE_GENERIC_READ | windows.DELETE, inherit: windows.NO_INHERITANCE},
	})

	oldFile, err := openLockFile(lockPath, os.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer oldFile.Close()

	release, err := Lock(t.Context(), lockPath, time.Second)
	if err != nil {
		t.Fatalf("Lock on readable stale file failed: %v", err)
	}
	defer release()

	if sameFile(oldFile, lockPath) {
		t.Fatal("stale lock file was not replaced with a new file")
	}
	sd, err := windows.GetNamedSecurityInfo(lockPath, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	if !ownLock(sd, user) {
		t.Fatal("replacement lock file is not owned by this account")
	}
}

func TestLockReportsReadableUnwritableHeldFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "x.lock")
	if err := os.WriteFile(lockPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	holder, err := openLockFile(lockPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	locked, err := tryLock(holder)
	if err != nil || !locked {
		t.Fatalf("tryLock(holder) = (%v, %v), want (true, nil)", locked, err)
	}
	defer unlock(holder)

	user, err := tokenUser()
	if err != nil {
		t.Fatal(err)
	}
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = TightenFile(lockPath) })
	setFileACL(t, lockPath, []aclEntry{
		{sid: system, rights: windows.GENERIC_ALL, inherit: windows.NO_INHERITANCE},
		{sid: user, rights: windows.FILE_GENERIC_READ | windows.DELETE, inherit: windows.NO_INHERITANCE},
	})

	release, ok, err := TryLock(lockPath)
	if release != nil {
		release()
	}
	var foreign *ForeignLockError
	if ok || !errors.As(err, &foreign) || !foreign.Held || !foreignHeld(err) {
		t.Fatalf("TryLock on held unreadable-for-write file = (ok=%v, err=%v), want ForeignLockError{Held: true}", ok, err)
	}

	release, err = Lock(t.Context(), lockPath, 50*time.Millisecond)
	if release != nil {
		release()
	}
	foreign = nil
	if !errors.As(err, &foreign) || !foreign.Held || !foreignHeld(err) {
		t.Fatalf("Lock on held unreadable-for-write file = %v, want ForeignLockError{Held: true}", err)
	}
}

func TestOpenLockSweepsBrokenSiblings(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "service.lock")
	broken := lockPath + ".deadbeef01234567.broken"
	unrelated := lockPath + ".keep.txt"
	if err := os.WriteFile(broken, []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unrelated, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openLock(lockPath)
	if err != nil {
		t.Fatalf("openLock failed: %v", err)
	}
	_ = f.Close()
	if _, err := os.Lstat(broken); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be swept by openLock, got err=%v", broken, err)
	}
	if _, err := os.Lstat(unrelated); err != nil {
		t.Fatalf("openLock removed unrelated sibling %s: %v", unrelated, err)
	}
}
