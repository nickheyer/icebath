package profile

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
)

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
	if err == nil || !strings.Contains(err.Error(), cmd+" already opens profile work.") {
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
