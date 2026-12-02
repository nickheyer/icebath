package terminal

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Texts the settings gave are told as the settings write them, item by item where both hold as many
func TestSaid(t *testing.T) {
	words := Said{}
	words.Add([]string{"/srv/data:/data", "/plain:/plain"}, []string{"${DATA}:/data", "/plain:/plain"})
	words.Add([]string{"a", "b"}, []string{"${BOTH}"})
	words.Add([]string{"kept"}, nil)
	if got := words.All([]string{"-v", "/srv/data:/data", "/plain:/plain", "a", "b", "kept"}); !slices.Equal(got,
		[]string{"-v", "${DATA}:/data", "/plain:/plain", "${BOTH}", "${BOTH}", "kept"}) {
		t.Fatalf("the words are told as %v", got)
	}
	if len(words) != 3 {
		t.Fatalf("words learned %v", words)
	}
	var none Said
	if none.Say("x") != "x" {
		t.Fatal("no words told a text as another")
	}
}

// The settings of the sandbox say a value as they write it: the place that is not there, and the credential files they hand a sandbox,
// which the sandbox reads at the path the variable names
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
		t.Fatalf("the place is written %q", got)
	}
	if _, err := tm.Configured(base); err == nil || !strings.Contains(err.Error(), `"${ICEBATH_TEST_PLACE}"`) ||
		strings.Contains(err.Error(), "never-shown") {
		t.Fatalf("a place that is not there is told as %v", err)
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
		t.Fatalf("the sandbox is handed %+v", mounts)
	}
	host, sandbox := mounts[0].Told()
	if host != filepath.Join(profile, "${ICEBATH_TEST_CRED}") || sandbox != SandboxProfile+"/${ICEBATH_TEST_CRED}" {
		t.Fatalf("the file is told as %s at %s", host, sandbox)
	}
	files, _ := Handed(base, "/home/box/.icebath", Skills{})
	if len(files) != 1 || files[0].Sandbox != "/home/box/.icebath/auth/never-shown.json" {
		t.Fatalf("the sandbox is handed %+v", files)
	}
	if _, sandbox := files[0].Told(); sandbox != "/home/box/.icebath/${ICEBATH_TEST_CRED}" {
		t.Fatalf("the handed file is told at %s", sandbox)
	}
	// A mount no setting names is told as it is
	if host, sandbox := (Mount{Host: "/a", Sandbox: "/b"}).Told(); host != "/a" || sandbox != "/b" {
		t.Fatalf("a mount is told as %s at %s", host, sandbox)
	}
}

// An extra skill folder the settings name by a reference is handed from the folder it comes to, and told as the settings write it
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
		t.Fatalf("the skill folders are told as %v", told)
	}
	if !slices.ContainsFunc(folders, func(m Mount) bool { return m.Host == shared }) {
		t.Fatalf("the folder the variable names is not handed: %+v", folders)
	}
}
