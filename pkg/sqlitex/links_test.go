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

// privilegeNotHeld is Windows ERROR_PRIVILEGE_NOT_HELD when the user lacks symlink creation privilege.
const privilegeNotHeld = syscall.Errno(1314)

// makeLink creates a symlink from name to target, skipping cleanly on Windows when symlink privileges are missing.
func makeLink(t *testing.T, target, name string) bool {
	t.Helper()
	err := os.Symlink(target, name)
	switch {
	case err == nil:
		return true
	case runtime.GOOS == "windows" && errors.Is(err, privilegeNotHeld):
		t.Logf("Windows refused symlink %s due to missing symlink privilege: %v", name, err)
		return false
	}
	t.Fatalf("symlink %s -> %s failed: %v", name, target, err)
	return false
}

// makeFile writes text to path and explicitly applies mode to bypass umask.
func makeFile(t *testing.T, path, text string, mode fs.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

// modeShown returns the expected permission bits reported by os.Stat after chmod(mode).
func modeShown(mode fs.FileMode) fs.FileMode {
	switch {
	case runtime.GOOS != "windows":
		return mode.Perm()
	case mode&0o200 == 0:
		return 0o444
	}
	return 0o666
}

// permAt returns the permission bits reported by os.Stat(path).
func permAt(t *testing.T, path string) fs.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}

// lstatAt returns os.Lstat info for path.
func lstatAt(t *testing.T, path string) fs.FileInfo {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info
}

// refusedAt verifies err is *Planted for path and matches syscall.ELOOP.
func refusedAt(t *testing.T, err error, path string) {
	t.Helper()
	planted, ok := errors.AsType[*Planted](err)
	if !ok || planted.Path != path {
		t.Fatalf("error for %s = %v; expected *Planted for that path", path, err)
	}
	if !errors.Is(err, syscall.ELOOP) {
		t.Fatalf("errors.Is(%v, syscall.ELOOP) = false for %s", err, path)
	}
}

func TestRefusePlantedPassesPathsThatAreNotLinks(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.db")
	makeFile(t, file, "SQLite format 3\x00", 0o600)
	for name, path := range map[string]string{
		"regular file": file,
		"directory":    dir,
		"missing path": filepath.Join(dir, "missing.db"),
	} {
		if err := RefusePlanted(path); err != nil {
			t.Errorf("RefusePlanted rejected %s (%s): %v", name, path, err)
		}
	}
	if OwnLink(file, lstatAt(t, file)) {
		t.Errorf("OwnLink accepted regular file %s", file)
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
			t.Errorf("%s owner %q missing from trusted owners %q", name, owner, trusted)
		}
	}
	if !OwnLink(link, lstatAt(t, link)) {
		t.Errorf("OwnLink rejected user symlink %s -> %s", link, target)
	}
	if err := RefusePlanted(link); err != nil {
		t.Errorf("RefusePlanted rejected user symlink %s -> %s: %v", link, target, err)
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
		t.Errorf("OwnLink accepted dangling symlink %s -> %s", link, target)
	}
	refusedAt(t, RefusePlanted(link), link)
	if _, err := os.Lstat(target); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing target %s exists or lstat failed: %v", target, err)
	}
}

// foreignFile finds an existing path not owned by the current user, returning false if all candidates belong to the current user (e.g., root).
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
		t.Fatal("owners returned empty slice")
	}
	foreign, owner, found := foreignFile()
	if !found {
		// All candidate paths belong to the current user; verify trusts directly with a synthetic foreign owner.
		if own := trusted[0]; trusts(trusted, own, own+"1") {
			t.Fatalf("trusts accepted foreign target owner %q against trusted %q", own+"1", trusted)
		}
		return
	}
	link := filepath.Join(t.TempDir(), "state.db")
	if !makeLink(t, foreign, link) {
		return
	}
	if OwnLink(link, lstatAt(t, link)) {
		t.Errorf("OwnLink accepted symlink %s -> %s owned by %q", link, foreign, owner)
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
		"user owns both":              {[]string{"1000"}, "1000", "1000", true},
		"foreign link":                {[]string{"1000"}, "1001", "1000", false},
		"foreign target":              {[]string{"1000"}, "1000", "0", false},
		"missing target":              {[]string{"1000"}, "1000", "", false},
		"unknown link owner":          {[]string{"1000"}, "", "1000", false},
		"empty trusted list":          {nil, "1000", "1000", false},
		"trusted Administrators link": {[]string{user, admins}, admins, user, true},
		"untrusted Administrators":    {[]string{user}, admins, user, false},
		"foreign Windows target":      {[]string{user, admins}, user, "S-1-5-18", false},
		"Administrators own both":     {[]string{user, admins}, admins, admins, true},
	} {
		if got := trusts(tc.trusted, tc.link, tc.target); got != tc.want {
			t.Errorf("%s: trusts(%q, %q, %q) = %v; expected %v", name, tc.trusted, tc.link, tc.target, got, tc.want)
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
				t.Errorf("target %s mode = %v; expected %v", target, got, want)
			}
		})
	}
}

func TestChmodNoFollowRefusesALinkSwappedInAfterTheCheck(t *testing.T) {
	// chmodNoFollow runs after the initial check in ChmodPinned, simulating a symlink swapped in after validation.
	dir := t.TempDir()
	target := filepath.Join(dir, "unrelated")
	makeFile(t, target, "unrelated", 0o644)
	link := filepath.Join(dir, "state.db")
	if !makeLink(t, target, link) {
		return
	}
	refusedAt(t, chmodNoFollow(link, 0o400), link)
	if got, want := permAt(t, target), modeShown(0o644); got != want {
		t.Errorf("target %s mode = %v; expected %v", target, got, want)
	}
	if lstatAt(t, link).Mode()&fs.ModeSymlink == 0 {
		t.Errorf("%s is no longer a symlink after refusal", link)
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
			t.Fatalf("file %s mode = %v after ChmodPinned(%v); expected %v", file, got, mode, want)
		}
	}
	before := permAt(t, dir)
	if err := ChmodPinned(dir, 0o600); err != nil {
		t.Errorf("ChmodPinned failed on directory %s: %v", dir, err)
	}
	if after := permAt(t, dir); after != before {
		t.Errorf("ChmodPinned changed directory %s mode from %v to %v", dir, before, after)
	}
	if err := ChmodPinned(filepath.Join(dir, "missing.db"), 0o600); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ChmodPinned on missing file returned %v; expected fs.ErrNotExist", err)
	}
}

func TestPlantedText(t *testing.T) {
	path := filepath.Join("profile", "state.db")
	want := "icebath refuses to open the database at " + path + " because the path is an untrusted symbolic link. icebath follows a symlink " +
		"only on the main database file when your user created the link and owns the existing target file. Remove the link or replace it with " +
		"the target file, then retry."
	if got := (&Planted{Path: path}).Error(); got != want {
		t.Errorf("Planted.Error() = %q; expected %q", got, want)
	}
}
