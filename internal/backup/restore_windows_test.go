//go:build windows

package backup

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func TestUntrustedRestoreRefusesRootedLinkTargets(t *testing.T) {
	b, key, original := keyedHost(t)
	archive := filepath.Join(t.TempDir(), "rooted-links.zip")
	writeUnsignedArchive(t, archive, handMade("rooted-links",
		linkMember("shared/back", `\Users`),
		linkMember("shared/slash", "/Users"),
	), map[string][]byte{
		"shared/back":  []byte(`\Users`),
		"shared/slash": []byte("/Users"),
	})
	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	const wantReason = "symlink target escapes backup directory (only allowed for trusted backups)"
	for _, member := range []string{"shared/back", "shared/slash"} {
		if !failedWith(out, member, wantReason) {
			t.Errorf("Restore Failed = %v, want %s refused with %q", out.Failed, member, wantReason)
		}
		dest := filepath.Join(b.root(), strings.TrimPrefix(member, "shared/"))
		if _, lerr := os.Lstat(dest); !errors.Is(lerr, fs.ErrNotExist) {
			t.Errorf("Lstat(%s) = %v, want ErrNotExist", dest, lerr)
		}
	}
	unchanged(t, key, original)
}

func TestStandCreatesAndReplacesJunctionOnWindows(t *testing.T) {
	root := t.TempDir()
	folderDir := filepath.Join(root, "folder")
	if err := os.MkdirAll(folderDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inner := filepath.Join(folderDir, "inner.txt")
	if err := os.WriteFile(inner, []byte("inside-folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	at := filepath.Join(root, "shortcut")
	w := writing{part: root, at: at, entry: Entry{Name: "shared/shortcut", Link: "folder"}}
	refused := &os.LinkError{Op: "symlink", Old: "folder", New: at, Err: windows.ERROR_PRIVILEGE_NOT_HELD}

	note, why := stand(w, refused)
	if why != "" || note != KeptJunction {
		t.Fatalf("stand(folder) = (%q, %q), want (%q, \"\")", note, why, KeptJunction)
	}
	if got, err := os.ReadFile(filepath.Join(at, "inner.txt")); err != nil || string(got) != "inside-folder" {
		t.Fatalf("ReadFile through junction = (%q, %v), want inside-folder", got, err)
	}

	// Calling stand a second time (and link when symlinks are refused) replaces the existing junction cleanly without touching target files.
	note, why = stand(w, refused)
	if why != "" || note != KeptJunction {
		t.Fatalf("second stand(folder) = (%q, %q), want (%q, \"\")", note, why, KeptJunction)
	}
	if got, err := os.ReadFile(filepath.Join(at, "inner.txt")); err != nil || string(got) != "inside-folder" {
		t.Fatalf("ReadFile after replacing junction = (%q, %v), want inside-folder", got, err)
	}
	unchanged(t, inner, []byte("inside-folder"))

	// Also verify link() replaces an existing junction cleanly (either with a symlink if allowed or a fresh junction if refused).
	u := &putting{}
	if why := link(w, false, u); why != "" {
		t.Fatalf("link() replacing junction failed: %s", why)
	}
	unchanged(t, inner, []byte("inside-folder"))
}

func TestUntrustedPutRefusesOutsideJunctionAndAllowsInsideJunction(t *testing.T) {
	b := planHost(t)
	root := b.root()
	src := folder{dir: t.TempDir()}
	body := []byte("member-data")

	outsideDir := t.TempDir()
	outJunction := filepath.Join(root, "j-out")
	if err := fsx.LinkJunction(outsideDir, "", outJunction); err != nil {
		t.Fatalf("Junction(outside): %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(src.path("j-out/file")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.path("j-out/file"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	wOut := writing{
		part:  root,
		at:    filepath.Join(outJunction, "file"),
		entry: Entry{Name: "j-out/file", Size: int64(len(body)), Digest: sha256Hex(body)},
	}
	if why := b.put(t.Context(), src, wOut, false, false, &putting{}); !strings.Contains(why, "passes through a link") {
		t.Fatalf("untrusted put through outside junction = %q, want passes through a link", why)
	}
	if fsx.Lexists(filepath.Join(outsideDir, "file")) {
		t.Fatal("untrusted put wrote file outside part through junction")
	}

	// Junction staying inside root succeeds.
	innerDir := filepath.Join(root, "inner")
	if err := os.MkdirAll(innerDir, 0o700); err != nil {
		t.Fatal(err)
	}
	inJunction := filepath.Join(root, "j-in")
	if err := fsx.LinkJunction(innerDir, "", inJunction); err != nil {
		t.Fatalf("Junction(inner): %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(src.path("j-in/file")), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.path("j-in/file"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	wIn := writing{
		part:  root,
		at:    filepath.Join(inJunction, "file"),
		entry: Entry{Name: "j-in/file", Size: int64(len(body)), Digest: sha256Hex(body)},
	}
	if why := b.put(t.Context(), src, wIn, false, false, &putting{}); why != "" {
		t.Fatalf("untrusted put through inside junction failed: %s", why)
	}
	unchanged(t, filepath.Join(innerDir, "file"), body)
}

func TestPlanTakeRecordsJunctionsAndSurvivesRenameAndRejoin(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "part")
	inner := filepath.Join(root, "inner")
	if err := os.MkdirAll(inner, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "external")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}

	jIn := filepath.Join(root, "j-in")
	if err := fsx.LinkJunction(inner, "", jIn); err != nil {
		t.Fatal(err)
	}
	jOut := filepath.Join(root, "j-out")
	if err := fsx.LinkJunction(outside, "", jOut); err != nil {
		t.Fatal(err)
	}

	takeLink := func(partDir, name string) string {
		t.Helper()
		at := filepath.Join(partDir, name)
		info, err := os.Lstat(at)
		if err != nil {
			t.Fatal(err)
		}
		p := plan{secrets: true}
		x := &part{name: sharedPart, dir: partDir}
		m, ok := p.take(x, []string{name}, at, info, local, nil, 0, map[string]bool{})
		if !ok {
			t.Fatalf("plan.take(%s) returned ok=false", at)
		}
		return m.link
	}

	if got := takeLink(root, "j-in"); got != "inner" {
		t.Fatalf("plan.take(inside junction) = %q, want inner", got)
	}
	wantOutside := filepath.ToSlash(fsx.Resolved(outside))
	if got := takeLink(root, "j-out"); got != wantOutside && got != filepath.ToSlash(outside) {
		t.Fatalf("plan.take(outside junction) = %q, want %q", got, wantOutside)
	}

	// Stand creates a LinkJunction with kept link text "inner"; plan.take preserves "inner" across Rename and Rejoin.
	stood := filepath.Join(root, "stood")
	w := writing{part: root, at: stood, entry: Entry{Name: "shared/stood", Link: "inner"}}
	if note, why := stand(w, &os.LinkError{Op: "symlink", Old: "inner", New: stood, Err: windows.ERROR_PRIVILEGE_NOT_HELD}); why != "" || note != KeptJunction {
		t.Fatalf("stand = (%q, %q), want (%q, \"\")", note, why, KeptJunction)
	}

	moved := filepath.Join(base, "moved")
	if err := os.Rename(root, moved); err != nil {
		t.Fatal(err)
	}
	if got := takeLink(moved, "stood"); got != "inner" {
		t.Fatalf("plan.take after Rename before Rejoin = %q, want inner", got)
	}
	if _, err := fsx.Rejoin(moved, ""); err != nil {
		t.Fatalf("Rejoin: %v", err)
	}
	if got := takeLink(moved, "stood"); got != "inner" {
		t.Fatalf("plan.take after Rejoin = %q, want inner", got)
	}
}

func TestParkedJunctionReasonEndsWithStagedJunction(t *testing.T) {
	probe := t.TempDir()
	if err := os.Symlink("target", filepath.Join(probe, "probe")); err == nil {
		t.Skip("host allows symbolic links; parked junction fallback only triggers when symlinks are refused")
	}

	b := planHost(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	archive := filepath.Join(t.TempDir(), "parked-junc.zip")
	innerBody := []byte("inside")
	writeUnsignedArchive(t, archive, handMade("parked-junc",
		fileMember("outside/home/notes/dir/file.txt", innerBody),
		linkMember("outside/home/notes/alias", "dir"),
	), map[string][]byte{
		"outside/home/notes/dir/file.txt": innerBody,
		"outside/home/notes/alias":        []byte("dir"),
	})

	out, err := b.Restore(t.Context(), archive, Restoring{Trust: true, Others: true}, nil)
	if err != nil || len(out.Failed) != 0 {
		t.Fatalf("Restore = (%+v, %v), want parked entries without failure", out, err)
	}
	idx := slices.IndexFunc(out.Parked, func(p Parked) bool {
		return strings.HasSuffix(filepath.ToSlash(p.Path), "/notes/alias")
	})
	if idx < 0 {
		t.Fatalf("Parked = %+v, want entry for notes/alias", out.Parked)
	}
	if !strings.HasSuffix(out.Parked[idx].Reason, stagedJunction) {
		t.Fatalf("Parked reason = %q, want suffix %q", out.Parked[idx].Reason, stagedJunction)
	}
}

func makeWideWindowsDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tokUser, err := windows.GetCurrentProcessToken().GetTokenUser()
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
	users, err := windows.CreateWellKnownSid(windows.WinBuiltinUsersSid)
	if err != nil {
		t.Fatal(err)
	}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	var entries []windows.EXPLICIT_ACCESS
	add := func(sid *windows.SID, rights windows.ACCESS_MASK) {
		pinner.Pin(sid)
		entries = append(entries, windows.EXPLICIT_ACCESS{
			AccessPermissions: rights,
			AccessMode:        windows.SET_ACCESS,
			Inheritance:       windows.SUB_CONTAINERS_AND_OBJECTS_INHERIT,
			Trustee: windows.TRUSTEE{
				TrusteeForm:  windows.TRUSTEE_IS_SID,
				TrusteeType:  windows.TRUSTEE_IS_UNKNOWN,
				TrusteeValue: windows.TrusteeValueFromSID(sid),
			},
		})
	}
	for _, sid := range []*windows.SID{tokUser.User.Sid, admins, system} {
		add(sid, windows.GENERIC_ALL)
	}
	add(users, windows.FILE_GENERIC_READ|windows.FILE_GENERIC_WRITE|windows.FILE_GENERIC_EXECUTE|windows.DELETE)
	acl, err := windows.ACLFromEntries(entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	err = windows.SetNamedSecurityInfo(dir, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
	if errors.Is(err, windows.ERROR_INVALID_FUNCTION) || errors.Is(err, windows.ERROR_NOT_SUPPORTED) {
		t.Skipf("volume does not support Windows ACLs: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func TestRestoredSecretIsOwnerOnly(t *testing.T) {
	b := planHost(t)
	wide := filepath.Join(t.TempDir(), "wide-part")
	makeWideWindowsDir(t, wide)

	src := folder{dir: t.TempDir()}
	secretData := []byte("API_KEY=top-secret\n")
	stateData := []byte("regular-state-content\n")
	if err := os.WriteFile(src.path("secret.env"), secretData, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.path("notes.txt"), stateData, 0o644); err != nil {
		t.Fatal(err)
	}

	secretDst := filepath.Join(wide, "secret.env")
	wSecret := writing{
		part:  wide,
		at:    secretDst,
		entry: Entry{Name: "secret.env", Size: int64(len(secretData)), Mode: 0o644, Digest: sha256Hex(secretData), Kind: Secret.String()},
	}
	if why := b.put(t.Context(), src, wSecret, true, false, &putting{}); why != "" {
		t.Fatalf("put(Secret) failed: %s", why)
	}
	if got, err := os.ReadFile(secretDst); err != nil || !bytes.Equal(got, secretData) {
		t.Fatalf("restored secret = (%q, %v), want %q", got, err, secretData)
	}
	if writers, err := fsx.Writers(secretDst); err != nil || writers != "" {
		t.Fatalf("Writers(restored secret) = (%q, %v), want (\"\", nil)", writers, err)
	}
	sd, err := windows.GetNamedSecurityInfo(secretDst, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatal(err)
	}
	ctrl, _, err := sd.Control()
	if err != nil {
		t.Fatal(err)
	}
	if ctrl&windows.SE_DACL_PROTECTED == 0 {
		t.Fatalf("restored secret DACL is not protected (control=%#x)", ctrl)
	}

	stateDst := filepath.Join(wide, "notes.txt")
	wState := writing{
		part:  wide,
		at:    stateDst,
		entry: Entry{Name: "notes.txt", Size: int64(len(stateData)), Mode: 0o644, Digest: sha256Hex(stateData), Kind: State.String()},
	}
	if why := b.put(t.Context(), src, wState, true, false, &putting{}); why != "" {
		t.Fatalf("put(State) failed: %s", why)
	}
	if writers, err := fsx.Writers(stateDst); err != nil || writers != "" {
		t.Fatalf("Writers(restored non-secret) = (%q, %v), want (\"\", nil)", writers, err)
	}
}
