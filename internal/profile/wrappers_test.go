package profile

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TestLauncherStartsTheServerWithoutArguments verifies that a launcher names its settings folder and profile in the environment and
// starts the icebath program with no arguments, because the program takes none, and that the launcher is read back as icebath's.
func TestLauncherStartsTheServerWithoutArguments(t *testing.T) {
	isolateAliasHome(t)
	folder := t.TempDir()
	path, err := makeAlias(folder, "job", "work")
	if err != nil {
		t.Fatal(err)
	}
	exe, err := install.Starter()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := "#!/bin/sh\n# icebath launcher work in " + folder + "\nICEBATH_HOME=" + strs.Quote(folder) + " ICEBATH_PROFILE=work exec " +
		strs.Quote(exe) + "\n"
	if runtime.GOOS == "windows" {
		want = "@echo off\r\nsetlocal\r\nrem icebath launcher work in " + folder + "\r\nset \"ICEBATH_HOME=" +
			strings.ReplaceAll(folder, "%", "%%") + "\"\r\nset \"ICEBATH_PROFILE=work\"\r\n\"" + strings.ReplaceAll(exe, "%", "%%") + "\"\r\n"
	}
	if string(data) != want {
		t.Fatalf("launcher script = %q, want %q", data, want)
	}
	for _, forwarded := range []string{`"$@"`, "%*", " -p "} {
		if strings.Contains(string(data), forwarded) {
			t.Errorf("launcher script passes arguments with %q: %q", forwarded, data)
		}
	}
	got, ok := readAlias(path)
	if !ok || got.profile != "work" || !sameFolder(got.folder, folder) {
		t.Fatalf("readAlias = (%+v, %v), want profile work in %s", got, ok, folder)
	}
	if mine, err := OurAlias("job"); err != nil || mine != path {
		t.Fatalf("OurAlias(job) = %q, %v, want %s", mine, err, path)
	}
}

// TestLauncherNamesAreNotRefusedForTheirWords verifies that a launcher may take a name such as status or update, which no icebath
// program argument claims, while the names icebath reserves stay refused.
func TestLauncherNamesAreNotRefusedForTheirWords(t *testing.T) {
	isolateAliasHome(t)
	folder := t.TempDir()
	for _, name := range []string{"status", "update", "profiles"} {
		conflict, err := collision(folder, name, "work")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(conflict, "icebath") {
			t.Errorf("collision(%s) = %q, want no refusal on icebath's account", name, conflict)
		}
	}
	if conflict, err := collision(folder, "icebath", "work"); err != nil || conflict != "icebath is reserved by icebath." {
		t.Fatalf("collision(icebath) = %q, %v, want the reserved refusal", conflict, err)
	}
}

func isolateAliasHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PREFIX", "")
}

func TestFollowAliasRewritesOwnRenamedAliasWithPathShadow(t *testing.T) {
	isolateAliasHome(t)
	folder := t.TempDir()

	// Put an unrelated executable named "job" ahead of AliasDir on PATH so collision("job") would report a conflict.
	earlier := t.TempDir()
	shadow := filepath.Join(earlier, "job")
	mode := os.FileMode(0o755)
	if runtime.GOOS == "windows" {
		shadow += ".bat"
		mode = 0o644
	}
	if err := os.WriteFile(shadow, []byte("#!/bin/sh\n"), mode); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", earlier+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, err := makeAlias(folder, "work", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := makeAlias(folder, "job", "work"); err != nil {
		t.Fatal(err)
	}

	done, failed := followAlias(folder, "work", "job")
	if failed != "" || done == "" {
		t.Fatalf("followAlias(work->job) = (done=%q, failed=%q), want success", done, failed)
	}

	oldPath, err := AliasPath("work")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := readAlias(oldPath); ok {
		t.Fatalf("old alias %s still exists after rename", oldPath)
	}
	newPath, err := AliasPath("job")
	if err != nil {
		t.Fatal(err)
	}
	got, ok := readAlias(newPath)
	if !ok || got.profile != "job" || !sameFolder(got.folder, folder) {
		t.Fatalf("job alias = (%+v, ok=%v), want profile=job in %s", got, ok, folder)
	}
}

func TestSetAliasRefusesTakeoverOfAnotherProfile(t *testing.T) {
	isolateAliasHome(t)
	dataDir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dataDir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")

	cfg := config.New(dataDir)
	t.Cleanup(func() { cfg.Close() })
	for _, name := range []string{"work", "job"} {
		if err := os.MkdirAll(cfg.ProfileDir(name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("work"); err != nil {
		t.Fatal(err)
	}

	profiles := New(cfg)
	const cmd = "icebath-alias-test-w"
	if _, err := profiles.SetAlias("work", cmd); err != nil {
		t.Fatalf("SetAlias(work, %s) failed: %v", cmd, err)
	}
	// Updating the owning profile's own alias stays allowed.
	if _, err := profiles.SetAlias("work", cmd); err != nil {
		t.Fatalf("repeating SetAlias(work, %s) failed: %v", cmd, err)
	}
	// Another profile cannot take over an alias already opening work.
	_, err := profiles.SetAlias("job", cmd)
	if err == nil || !strings.Contains(err.Error(), cmd+" already starts the icebath server on the profile work.") {
		t.Fatalf("SetAlias(job, %s) err = %v, want conflict naming work", cmd, err)
	}
	path, err := AliasPath(cmd)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := readAlias(path); !ok || got.profile != "work" {
		t.Fatalf("alias %s = (%+v, ok=%v), want profile=work preserved", cmd, got, ok)
	}
}
