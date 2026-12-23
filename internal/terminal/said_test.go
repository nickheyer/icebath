package terminal

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Said maps resolved values back to their written forms, pairing 1:1 when slice lengths match.
func TestSaid(t *testing.T) {
	words := Said{}
	words.Add([]string{"/srv/data:/data", "/plain:/plain"}, []string{"${DATA}:/data", "/plain:/plain"})
	words.Add([]string{"a", "b"}, []string{"${BOTH}"})
	words.Add([]string{"kept"}, nil)
	if got := words.All([]string{"-v", "/srv/data:/data", "/plain:/plain", "a", "b", "kept"}); !slices.Equal(got,
		[]string{"-v", "${DATA}:/data", "/plain:/plain", "${BOTH}", "${BOTH}", "kept"}) {
		t.Fatalf("words.All() = %v", got)
	}
	if len(words) != 3 {
		t.Fatalf("len(words) = %d, want 3 (%v)", len(words), words)
	}
	var none Said
	if none.Say("x") != "x" {
		t.Fatal("nil Said modified text")
	}
}

// Sandbox configuration and credential file errors report raw ${VAR} references instead of expanded values.
func TestTheSandboxSettingsAreToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("TERMINAL_ENV", "")
	base := config.New(dir)
	tm := New(base, hooks.New(base))
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		base.Close()
	})
	t.Setenv("ICEBATH_TEST_PLACE", "never-shown-place")
	t.Setenv("ICEBATH_TEST_CRED", "auth/never-shown.json")
	if err := base.Set(terminalconfig.Backend, "${ICEBATH_TEST_PLACE}"); err != nil {
		t.Fatal(err)
	}
	if got := Written(base, terminalconfig.Backend); got != "${ICEBATH_TEST_PLACE}" {
		t.Fatalf("Written() = %q, want ${ICEBATH_TEST_PLACE}", got)
	}
	if _, err := tm.Configured(base); err == nil || !strings.Contains(err.Error(), `"${ICEBATH_TEST_PLACE}"`) ||
		strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("expected raw ${ICEBATH_TEST_PLACE} in error, got %v", err)
	}
	profile := base.ProfileDir("default")
	file := filepath.Join(profile, "auth", "never-shown.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := base.Set(terminalconfig.CredentialFiles, []any{"${ICEBATH_TEST_CRED}"}); err != nil {
		t.Fatal(err)
	}
	mounts := CredentialFiles(base)
	if len(mounts) != 1 || mounts[0].Host != fsx.Resolved(file) || mounts[0].Sandbox != SandboxProfile+"/auth/never-shown.json" {
		t.Fatalf("CredentialFiles() = %+v", mounts)
	}
	host, sandbox := mounts[0].Told()
	if host != filepath.Join(profile, "${ICEBATH_TEST_CRED}") || sandbox != SandboxProfile+"/${ICEBATH_TEST_CRED}" {
		t.Fatalf("Mount.Told() = (%s, %s)", host, sandbox)
	}
	files, _ := Handed(base, "/home/box/.icebath", Skills{})
	if len(files) != 1 || files[0].Sandbox != "/home/box/.icebath/auth/never-shown.json" {
		t.Fatalf("Handed() = %+v", files)
	}
	if _, sandbox := files[0].Told(); sandbox != "/home/box/.icebath/${ICEBATH_TEST_CRED}" {
		t.Fatalf("Mount.Told() sandbox = %s", sandbox)
	}
	// Unmapped mounts return their fields unchanged.
	if host, sandbox := (Mount{Host: "/a", Sandbox: "/b"}).Told(); host != "/a" || sandbox != "/b" {
		t.Fatalf("unmapped Mount.Told() = (%s, %s)", host, sandbox)
	}
}

// External skill directories mount from their resolved path and display their raw written form.
func TestHandedSkillFoldersAreToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	base := config.New(dir)
	tm := New(base, hooks.New(base))
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		base.Close()
	})
	shared, plain := filepath.Join(dir, "shared-never-shown"), filepath.Join(dir, "plain")
	for _, folder := range []string{shared, plain} {
		if err := os.MkdirAll(folder, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	_, folders := Handed(base, "/home/box/.icebath", Skills{External: []string{shared, plain}, ShownExternal: []string{"${SKILLS}", plain}})
	var told []string
	for _, mount := range folders {
		if strings.Contains(mount.Sandbox, "external_skills") {
			host, _ := mount.Told()
			told = append(told, host)
		}
	}
	if !slices.Equal(told, []string{"${SKILLS}", plain}) {
		t.Fatalf("external skill folders = %v", told)
	}
	if !slices.ContainsFunc(folders, func(m Mount) bool { return m.Host == shared }) {
		t.Fatalf("missing resolved folder %s in %+v", shared, folders)
	}
}

// TestHandedMakesTheProfileSkillsFolder verifies Handed creates a missing profile skills directory when Skills.Own is
// provided and creates nothing when Skills.Own is empty.
func TestHandedMakesTheProfileSkillsFolder(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })

	skillsDir := filepath.Join(cfg.ProfileDir("default"), "skills")
	if err := os.RemoveAll(skillsDir); err != nil {
		t.Fatal(err)
	}

	// Empty Skills{} must not return a skills mount or create the folder.
	_, folders := Handed(cfg, "/home/box/.icebath", Skills{})
	if slices.ContainsFunc(folders, func(m Mount) bool { return m.Sandbox == "/home/box/.icebath/skills" }) {
		t.Fatalf("Handed(Skills{}) unexpectedly returned a skills mount: %+v", folders)
	}
	if fsx.Lexists(skillsDir) {
		t.Fatalf("Handed(Skills{}) unexpectedly created %s", skillsDir)
	}

	// Non-empty Skills.Own creates the folder and includes its sandbox mount.
	_, folders = Handed(cfg, "/home/box/.icebath", Skills{Own: skillsDir})
	if !fsx.IsDir(skillsDir) {
		t.Fatalf("Handed(Skills{Own}) did not create %s", skillsDir)
	}
	if !slices.ContainsFunc(folders, func(m Mount) bool { return m.Sandbox == "/home/box/.icebath/skills" }) {
		t.Fatalf("Handed(Skills{Own}) missing skills mount in %+v", folders)
	}
}
