package sqlitex

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"testing"
)

// privilegeNotHeld is ERROR_PRIVILEGE_NOT_HELD, the error Windows gives when the user lacks the right to make a symbolic link
const privilegeNotHeld = syscall.Errno(1314)

// makeLink makes a symbolic link at name that points to target and reports whether the system made it. Only Windows may refuse, and only
// when the user lacks the right to make links: makeLink checks that the refusal is exactly that error and fails the test on any other
func makeLink(t *testing.T, target, name string) bool {
	t.Helper()
	err := os.Symlink(target, name)
	switch {
	case err == nil:
		return true
	case runtime.GOOS == "windows" && errors.Is(err, privilegeNotHeld):
		t.Logf("Windows refused the link %s because the user lacks the right to make links: %v", name, err)
		return false
	}
	t.Fatalf("making the link %s to %s failed: %v", name, target, err)
	return false
}

// makeFile writes text to a new file at path and then sets its mode, so the umask leaves the mode as given
func makeFile(t *testing.T, path, text string, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// modeShown returns the permission bits that os.Stat reports after a chmod to mode. Windows keeps only the read-only attribute, which Go
// reports as 0o444, and reports 0o666 for every writable file
func modeShown(mode fs.FileMode) fs.FileMode {
	switch {
	case runtime.GOOS != "windows":
		return mode.Perm()
	case mode&0o200 == 0:
		return 0o444
	}
	return 0o666
}

// permAt returns the permission bits that os.Stat reports for the file at path
func permAt(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// lstatAt returns the os.Lstat info for path
func lstatAt(t *testing.T, path string) fs.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// refusedAt fails the test unless err is a *Planted error for path that errors.Is matches to syscall.ELOOP
func refusedAt(t *testing.T, err error, path string) {
	t.Helper()
	planted, ok := errors.AsType[*Planted](err)
	if !ok || planted.Path != path {
		t.Fatalf("the error for %s is %v, and a *Planted error for that path was expected", path, err)
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("errors.Is does not match the refusal for %s to syscall.ELOOP", path)
	}
}

func TestRefusePlantedPassesPathsThatAreNotLinks(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.db")
	makeFile(t, file, "SQLite format 3\x00", 0o600)
	for name, path := range map[string]string{
		"a regular file": file,
		"a folder":       dir,
		"a missing path": filepath.Join(dir, "missing.db"),
	} {
		if err := RefusePlanted(path); err != nil {
			t.Errorf("RefusePlanted refused %s at %s: %v", name, path, err)
		}
	}
	if OwnLink(file, lstatAt(t, file)) {
		t.Errorf("OwnLink accepted the regular file %s as a link", file)
	}
}

func TestOwnLinkAcceptsTheUserLinkToTheUserFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "elsewhere.db")
	makeFile(t, target, "SQLite format 3\x00", 0o600)
	link := filepath.Join(dir, "state.db")
	if !makeLink(t, target, link) {
		return
	}
	trusted := owners()
	for name, owner := range map[string]string{"link": ownerAt(link, true), "target": ownerAt(link, false)} {
		if !slices.Contains(trusted, owner) {
			t.Errorf("the %s owner %q that the system reports is missing from the trusted owners %q", name, owner, trusted)
		}
	}
	if !OwnLink(link, lstatAt(t, link)) {
		t.Errorf("OwnLink refused the link %s that the user made to the user file %s", link, target)
	}
	if err := RefusePlanted(link); err != nil {
		t.Errorf("RefusePlanted refused the link %s that the user made to the user file %s: %v", link, target, err)
	}
}

func TestRefusePlantedRefusesADanglingLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "unmounted", "state.db")
	link := filepath.Join(dir, "state.db")
	if !makeLink(t, target, link) {
		return
	}
	if OwnLink(link, lstatAt(t, link)) {
		t.Errorf("OwnLink accepted the link %s to the missing file %s", link, target)
	}
	refusedAt(t, RefusePlanted(link), link)
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the missing target %s exists after the refusal, or its check failed: %v", target, err)
	}
}

// foreignFile returns an existing path that the user running the test does not own, with its owner. It returns false when every
// candidate belongs to that user, for example when the test runs as root
func foreignFile() (string, string, bool) {
	candidates := []string{"/", "/etc", "/usr", "/bin"}
	if runtime.GOOS == "windows" {
		system := os.Getenv("SystemRoot")
		candidates = []string{system, filepath.Join(system, "System32")}
	}
	trusted := owners()
	for _, path := range candidates {
		if owner := ownerAt(path, false); owner != "" && !slices.Contains(trusted, owner) {
			return path, owner, true
		}
	}
	return "", "", false
}

func TestOwnLinkRefusesALinkToAForeignFile(t *testing.T) {
	trusted := owners()
	if len(trusted) == 0 {
		t.Fatal("owners returned an empty list for the user running the test")
	}
	foreign, owner, found := foreignFile()
	if !found {
		// Every candidate belongs to the user running the test, so the test constructs a foreign owner for the target instead
		if own := trusted[0]; trusts(trusted, own, own+"1") {
			t.Fatalf("trusts accepted a link to a target owned by %q while the trusted owners are %q", own+"1", trusted)
		}
		return
	}
	link := filepath.Join(t.TempDir(), "state.db")
	if !makeLink(t, foreign, link) {
		return
	}
	if OwnLink(link, lstatAt(t, link)) {
		t.Errorf("OwnLink accepted the link %s to %s, which %q owns", link, foreign, owner)
	}
	refusedAt(t, RefusePlanted(link), link)
}

func TestTrustsNeedsBothEndsTrusted(t *testing.T) {
	const (
		user   = "S-1-5-21-1004336348-1177238915-682003330-1001"
		admins = "S-1-5-32-544"
	)
	for name, tc := range map[string]struct {
		trusted      []string
		link, target string
		want         bool
	}{
		"the user owns both ends":                    {[]string{"1000"}, "1000", "1000", true},
		"another user owns the link":                 {[]string{"1000"}, "1001", "1000", false},
		"another user owns the target":               {[]string{"1000"}, "1000", "0", false},
		"the target is missing":                      {[]string{"1000"}, "1000", "", false},
		"the link owner is unknown":                  {[]string{"1000"}, "", "1000", false},
		"no owner is trusted":                        {nil, "1000", "1000", false},
		"the Administrators group made the link":     {[]string{user, admins}, admins, user, true},
		"the Administrators group is not trusted":    {[]string{user}, admins, user, false},
		"a stranger owns the target on Windows too":  {[]string{user, admins}, user, "S-1-5-18", false},
		"both ends belong to the Administrators too": {[]string{user, admins}, admins, admins, true},
	} {
		if got := trusts(tc.trusted, tc.link, tc.target); got != tc.want {
			t.Errorf("%s: trusts(%q, %q, %q) returned %v, and %v was expected", name, tc.trusted, tc.link, tc.target, got, tc.want)
		}
	}
}

func TestChmodPinnedRefusesPlantedJournalLinks(t *testing.T) {
	for _, suffix := range []string{"-wal", "-shm"} {
		t.Run(suffix, func(t *testing.T) {
			dir := t.TempDir()
			database := filepath.Join(dir, "state.db")
			makeFile(t, database, "SQLite format 3\x00", 0o600)
			target := filepath.Join(dir, "target.db")
			makeFile(t, target, "kept", 0o644)
			link := database + suffix
			if !makeLink(t, target, link) {
				return
			}
			refusedAt(t, ChmodPinned(link, 0o400), link)
			if got, want := permAt(t, target), modeShown(0o644); got != want {
				t.Errorf("the link target %s has the mode %v after the refusal, and %v was expected", target, got, want)
			}
		})
	}
}

func TestChmodNoFollowRefusesALinkSwappedInAfterTheCheck(t *testing.T) {
	// chmodNoFollow is the stage that runs after the check in ChmodPinned, so a link at the path here is exactly the state that a link
	// swapped in after the check leaves
	dir := t.TempDir()
	target := filepath.Join(dir, "unrelated")
	makeFile(t, target, "unrelated", 0o644)
	link := filepath.Join(dir, "state.db")
	if !makeLink(t, target, link) {
		return
	}
	refusedAt(t, chmodNoFollow(link, 0o400), link)
	if got, want := permAt(t, target), modeShown(0o644); got != want {
		t.Errorf("the link target %s has the mode %v after the refusal, and %v was expected", target, got, want)
	}
	if lstatAt(t, link).Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the link %s is no longer a link after the refusal", link)
	}
}

func TestChmodPinnedSetsTheModeAsked(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.db")
	makeFile(t, file, "SQLite format 3\x00", 0o644)
	for _, mode := range []fs.FileMode{0o400, 0o640, 0o600} {
		if err := ChmodPinned(file, mode); err != nil {
			t.Fatalf("ChmodPinned(%s, %v) failed: %v", file, mode, err)
		}
		if got, want := permAt(t, file), modeShown(mode); got != want {
			t.Fatalf("the file %s has the mode %v after ChmodPinned asked for %v, and %v was expected", file, got, mode, want)
		}
	}
	before := permAt(t, dir)
	if err := ChmodPinned(dir, 0o600); err != nil {
		t.Errorf("ChmodPinned failed on the folder %s, which it leaves alone: %v", dir, err)
	}
	if after := permAt(t, dir); after != before {
		t.Errorf("ChmodPinned changed the folder %s from %v to %v", dir, before, after)
	}
	if err := ChmodPinned(filepath.Join(dir, "missing.db"), 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ChmodPinned on a missing file returned %v, and an error matching fs.ErrNotExist was expected", err)
	}
}

func TestPlantedText(t *testing.T) {
	path := filepath.Join("profile", "state.db")
	want := "icebath won't use the database at " + path + ", because the path is a symbolic link that icebath does not follow. icebath " +
		"follows a link only at the database file itself, and only when your user made the link and owns its target file, which must exist. " +
		"Remove the link or replace it with the target file, then try again."
	if got := (&Planted{Path: path}).Error(); got != want {
		t.Errorf("the refusal reads %q, and %q was expected", got, want)
	}
}
