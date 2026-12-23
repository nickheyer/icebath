package profile

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/profile/home"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

func isolateStorageEnv(t *testing.T, base, root string) {
	t.Helper()
	t.Setenv("HOME", base)
	t.Setenv(config.ManagedDirEnv, filepath.Join(base, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv(home.Variable, root)
	t.Setenv(home.SuffixVariable, "")
	t.Setenv(home.ModeVariable, "")
	t.Setenv(home.SkipVariable, "")
	t.Setenv(home.ContainerVariable, "")
}

func symlinkOrSkip(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable in this environment: %v", err)
	}
}

func cleanTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func TestStorageErrorFormattingAndUnwrap(t *testing.T) {
	cause := errors.New("/home/user/.config/icebath points to /mnt/vault/icebath, which does not exist")
	err := &StorageError{
		Path:  "/home/user/.config/icebath/profiles/default",
		Links: []string{"/home/user/.config/icebath -> /mnt/vault/icebath"},
		Err:   cause,
	}
	if !errors.Is(err, cause) {
		t.Fatalf("Unwrap did not expose %v", cause)
	}
	got := err.Error()
	for _, want := range []string{
		"icebath cannot use directory /home/user/.config/icebath/profiles/default:",
		"/home/user/.config/icebath points to /mnt/vault/icebath, which does not exist.",
		"Symlinks along path: /home/user/.config/icebath -> /mnt/vault/icebath.",
		"icebath will not replace symlinks or create symlink targets.",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("StorageError.Error() = %q; want substring %q", got, want)
		}
	}
	if strings.Contains(got, "..") {
		t.Fatalf("StorageError.Error() has double period: %q", got)
	}

	plain := &StorageError{Path: "/srv/icebath", Err: errors.New("/srv/icebath does not exist.")}
	if strings.Contains(plain.Error(), "Symlinks along path:") || strings.Contains(plain.Error(), "..") {
		t.Fatalf("plain StorageError.Error() = %q", plain.Error())
	}
}

func TestDanglingLinkIsRefusedAndNamedWithTarget(t *testing.T) {
	base := cleanTempDir(t)

	t.Run("dangling root link refuses start and never creates target", func(t *testing.T) {
		root := filepath.Join(base, "root-link")
		missingParent := filepath.Join(base, "missing-mount")
		target := filepath.Join(missingParent, "icebath")
		symlinkOrSkip(t, target, root)

		isolateStorageEnv(t, base, root)
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)

		var warn bytes.Buffer
		err := p.Load(context.Background(), "", "", &warn)
		if err == nil {
			t.Fatal("Load succeeded on dangling root link; want refusal")
		}
		se, ok := errors.AsType[*StorageError](err)
		if !ok {
			t.Fatalf("Load returned %T (%v); want *StorageError", err, err)
		}
		var status interface {
			error
			ExitCode() int
		}
		if !errors.As(err, &status) || status.ExitCode() != 1 {
			t.Fatalf("Load refusal exit code missing: %v", err)
		}
		msg := se.Error()
		for _, want := range []string{root, target, "which does not exist", "Symlinks along path:"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("StorageError = %q; want %q", msg, want)
			}
		}
		if !strings.Contains(warn.String(), "✗ "+msg) {
			t.Fatalf("stderr refusal = %q; want ✗ %q", warn.String(), msg)
		}
		if fsx.Lexists(missingParent) || fsx.Lexists(target) {
			t.Fatalf("missing mount target was materialized on disk")
		}
	})

	t.Run("dangling link below root is refused and named with target", func(t *testing.T) {
		root := filepath.Join(base, "real-root")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatal(err)
		}
		profilesLink := filepath.Join(root, "profiles")
		target := filepath.Join(base, "unmounted", "profiles")
		symlinkOrSkip(t, target, profilesLink)

		isolateStorageEnv(t, base, root)
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)

		err := p.ensure(cfg.ProfileDir(Default), Settled(cfg))
		se, ok := errors.AsType[*StorageError](err)
		if !ok {
			t.Fatalf("ensure returned %v; want *StorageError", err)
		}
		if !strings.Contains(se.Error(), profilesLink) || !strings.Contains(se.Error(), target) {
			t.Fatalf("StorageError = %q; want link %q and target %q", se.Error(), profilesLink, target)
		}
		if fsx.Lexists(filepath.Dir(target)) {
			t.Fatalf("dangling link target parent was created")
		}
	})

	t.Run("link to regular file is refused", func(t *testing.T) {
		fileTarget := filepath.Join(base, "regular-file")
		if err := os.WriteFile(fileTarget, []byte("data"), 0o600); err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "file-link")
		symlinkOrSkip(t, fileTarget, root)

		found, err := Links(filepath.Join(root, "profiles", "default"))
		if err == nil {
			t.Fatal("Links succeeded on link to regular file; want error")
		}
		if len(found) == 0 || !strings.Contains(err.Error(), root) || !strings.Contains(err.Error(), fileTarget) {
			t.Fatalf("Links = %v, %v; want link %q and target %q", found, err, root, fileTarget)
		}
	})

	t.Run("cyclic link is refused", func(t *testing.T) {
		a := filepath.Join(base, "loop-a")
		b := filepath.Join(base, "loop-b")
		symlinkOrSkip(t, b, a)
		symlinkOrSkip(t, a, b)

		found, err := Links(filepath.Join(a, "profiles"))
		if err == nil {
			t.Fatal("Links succeeded on cyclic link; want error")
		}
		if len(found) == 0 || !strings.Contains(err.Error(), a) || !strings.Contains(err.Error(), b) {
			t.Fatalf("Links = %v, %v; want link %q and target %q", found, err, a, b)
		}
	})
}

func TestLinkedProfileFolderIsNeverChmodded(t *testing.T) {
	base := cleanTempDir(t)

	t.Run("linked root skips all folders below it", func(t *testing.T) {
		realRoot := filepath.Join(base, "real-vault")
		if err := os.MkdirAll(filepath.Join(realRoot, "profiles", Default, "memories"), 0o755); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			for _, dir := range []string{realRoot, filepath.Join(realRoot, "profiles"), filepath.Join(realRoot, "profiles", Default)} {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}
		root := filepath.Join(base, "linked-root")
		symlinkOrSkip(t, realRoot, root)

		if !operatorLinked(root, root) {
			t.Fatalf("operatorLinked(%q, %q) = false; want true", root, root)
		}
		if !operatorLinked(root, filepath.Join(root, "profiles", Default)) {
			t.Fatalf("operatorLinked below linked root = false; want true")
		}
		if got := folders(root); len(got) != 0 {
			t.Fatalf("folders(%q) = %v; want empty for linked root", root, got)
		}

		isolateStorageEnv(t, base, root)
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		if unsettled := Unsettled(cfg, 10); len(unsettled) != 0 {
			t.Fatalf("Unsettled = %v; want empty for linked root", unsettled)
		}
		changed, problems := Settle(cfg, nil)
		if changed != 0 || len(problems) != 0 {
			t.Fatalf("Settle = (%d, %v); want (0, nil)", changed, problems)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(filepath.Join(realRoot, "profiles", Default))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o755 {
				t.Fatalf("linked profile target mode = %04o; want 0755 untouched", info.Mode().Perm())
			}
		}
	})

	t.Run("linked profile folder is skipped while unlinked sibling is secured", func(t *testing.T) {
		root := filepath.Join(base, "home-mixed")
		outsideWork := filepath.Join(base, "outside-work")
		outsideLogs := filepath.Join(base, "outside-logs")
		for _, dir := range []string{
			filepath.Join(root, "profiles", Default, "memories"),
			filepath.Join(outsideWork, "memories"),
			outsideLogs,
		} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		workLink := filepath.Join(root, "profiles", "work")
		logsLink := filepath.Join(root, "logs")
		symlinkOrSkip(t, outsideWork, workLink)
		symlinkOrSkip(t, outsideLogs, logsLink)

		if runtime.GOOS != "windows" {
			for _, dir := range []string{
				root,
				filepath.Join(root, "profiles"),
				filepath.Join(root, "profiles", Default),
				filepath.Join(root, "profiles", Default, "memories"),
				outsideWork,
				filepath.Join(outsideWork, "memories"),
				outsideLogs,
			} {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}

		if !operatorLinked(root, workLink) || !operatorLinked(root, filepath.Join(workLink, "memories")) {
			t.Fatalf("operatorLinked did not detect linked profile folder")
		}
		if operatorLinked(root, filepath.Join(root, "profiles", Default)) {
			t.Fatalf("operatorLinked flagged unlinked default profile")
		}

		listed := folders(root)
		for _, excluded := range []string{workLink, filepath.Join(workLink, "memories"), logsLink} {
			if slices.Contains(listed, excluded) {
				t.Fatalf("folders(%q) included linked path %q", root, excluded)
			}
		}
		if !slices.Contains(listed, filepath.Join(root, "profiles", Default)) {
			t.Fatalf("folders(%q) missing unlinked default profile: %v", root, listed)
		}

		isolateStorageEnv(t, base, root)
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)
		changed, problems := Settle(cfg, nil)
		if len(problems) != 0 {
			t.Fatalf("Settle problems = %v", problems)
		}
		p.secureProfile("work")

		if runtime.GOOS != "windows" {
			if changed == 0 {
				t.Fatal("Settle changed 0 unlinked folders; want > 0")
			}
			for _, untouched := range []string{outsideWork, filepath.Join(outsideWork, "memories"), outsideLogs} {
				info, err := os.Stat(untouched)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o755 {
					t.Fatalf("linked folder %q mode changed to %04o; want 0755", untouched, info.Mode().Perm())
				}
			}
			info, err := os.Stat(filepath.Join(root, "profiles", Default))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o700 {
				t.Fatalf("unlinked default profile mode = %04o; want 0700", info.Mode().Perm())
			}
		}
	})

	t.Run("link above root does not block securing", func(t *testing.T) {
		realParent := filepath.Join(base, "real-parent")
		if err := os.MkdirAll(realParent, 0o755); err != nil {
			t.Fatal(err)
		}
		aliasParent := filepath.Join(base, "alias-parent")
		symlinkOrSkip(t, realParent, aliasParent)

		root := filepath.Join(aliasParent, "icebath")
		def := filepath.Join(root, "profiles", Default)
		if err := os.MkdirAll(def, 0o755); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			for _, dir := range []string{root, filepath.Join(root, "profiles"), def} {
				if err := os.Chmod(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}
		if operatorLinked(root, root) || operatorLinked(root, def) {
			t.Fatalf("operatorLinked counted a link above root %q", root)
		}
		listed := folders(root)
		if !slices.Contains(listed, root) || !slices.Contains(listed, def) {
			t.Fatalf("folders(%q) = %v; want root and default profile", root, listed)
		}

		isolateStorageEnv(t, base, root)
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		if _, problems := Settle(cfg, nil); len(problems) != 0 {
			t.Fatalf("Settle problems = %v", problems)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(def)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o700 {
				t.Fatalf("default profile under aliased parent mode = %04o; want 0700", info.Mode().Perm())
			}
		}
	})
}

func TestPackageManagerHomeIsNotMadeByUser(t *testing.T) {
	base := cleanTempDir(t)

	t.Run("missing managed root is refused without mkdir", func(t *testing.T) {
		root := filepath.Join(base, "var-lib-icebath")
		isolateStorageEnv(t, base, root)
		t.Setenv(config.ManagedSystemEnv, "nixos")

		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)

		var warn bytes.Buffer
		err := p.Load(context.Background(), "", "", &warn)
		if err == nil {
			t.Fatal("Load succeeded on missing managed root; want refusal")
		}
		se, ok := errors.AsType[*StorageError](err)
		if !ok {
			t.Fatalf("Load returned %T (%v); want *StorageError", err, err)
		}
		if !strings.Contains(se.Error(), root) || !strings.Contains(se.Error(), "nixos creates it; run its activation again") {
			t.Fatalf("StorageError = %q; want root %q and nixos activation message", se.Error(), root)
		}
		if fsx.Lexists(root) {
			t.Fatalf("managed home root %q was created by user start", root)
		}
	})

	t.Run("existing managed root creates group-shared subfolders with parent setgid", func(t *testing.T) {
		serviceHome := filepath.Join(base, "service-home")
		if err := os.MkdirAll(serviceHome, 0o770); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(serviceHome, 0o770|fs.ModeSetgid); err != nil {
				t.Fatal(err)
			}
		}
		root := filepath.Join(base, "user-link")
		symlinkOrSkip(t, serviceHome, root)

		isolateStorageEnv(t, base, root)
		t.Setenv(config.ManagedSystemEnv, "nixos")
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)

		h := Settled(cfg)
		if h.Made != 0o770 {
			t.Fatalf("Settled managed Home.Made = %04o; want 0770", h.Made)
		}
		if err := p.ensure(cfg.ProfileDir(Default), h); err != nil {
			t.Fatalf("ensure under existing managed root failed: %v", err)
		}
		if runtime.GOOS != "windows" {
			for _, made := range []string{filepath.Join(serviceHome, "profiles"), filepath.Join(serviceHome, "profiles", Default)} {
				info, err := os.Stat(made)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != 0o770 {
					t.Fatalf("%s mode = %04o; want 0770", made, info.Mode().Perm())
				}
				if info.Mode()&fs.ModeSetgid == 0 {
					t.Fatalf("%s did not inherit parent setgid bit (mode %v)", made, info.Mode())
				}
			}
		}
	})

	t.Run("managed ensure does not chmod pre-existing subfolder", func(t *testing.T) {
		root := filepath.Join(base, "existing-managed")
		profilesDir := filepath.Join(root, "profiles")
		if err := os.MkdirAll(profilesDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Chmod(root, 0o770); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(profilesDir, 0o750); err != nil {
				t.Fatal(err)
			}
		}
		isolateStorageEnv(t, base, root)
		t.Setenv(config.ManagedSystemEnv, "nixos")
		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)

		if err := p.ensure(cfg.ProfileDir(Default), Settled(cfg)); err != nil {
			t.Fatalf("ensure failed: %v", err)
		}
		if runtime.GOOS != "windows" {
			preInfo, err := os.Stat(profilesDir)
			if err != nil {
				t.Fatal(err)
			}
			if preInfo.Mode().Perm() != 0o750 {
				t.Fatalf("pre-existing profiles mode = %04o; want 0750 untouched", preInfo.Mode().Perm())
			}
			defInfo, err := os.Stat(filepath.Join(profilesDir, Default))
			if err != nil {
				t.Fatal(err)
			}
			if defInfo.Mode().Perm() != 0o770 {
				t.Fatalf("newly created default profile mode = %04o; want 0770", defInfo.Mode().Perm())
			}
		}
	})

	t.Run("non-managed load uses Home.Made policy mode", func(t *testing.T) {
		root := filepath.Join(base, "asked-mode-home")
		isolateStorageEnv(t, base, root)
		t.Setenv(home.ModeVariable, "0750")

		cfg := config.New(root)
		t.Cleanup(func() { cfg.Close() })
		p := New(cfg)
		t.Cleanup(func() { _ = p.Close() })

		var warn bytes.Buffer
		if err := p.Load(context.Background(), "", "", &warn); err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if runtime.GOOS != "windows" {
			info, err := os.Stat(cfg.ProfileDir(Default))
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o750 {
				t.Fatalf("default profile mode = %04o; want 0750", info.Mode().Perm())
			}
		}
	})
}
