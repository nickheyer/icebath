package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	sshconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// Verify every profile of this computer, and the same profile on another computer, keeps its files in a folder of its own on the SSH host,
// none inside another nor inside the ~/.icebath of an icebath installed there, and that a profile gets the same folder every session.
func TestEachProfileKeepsItsOwnRemoteFolder(t *testing.T) {
	here, there := config.New(filepath.Join(t.TempDir(), "here")), config.New(filepath.Join(t.TempDir(), "there"))
	t.Cleanup(func() {
		here.Close()
		there.Close()
	})
	backend := registrant{}.Backends()[0]
	folders := map[string]string{}
	for name, cfg := range map[string]*config.Config{"default": here.In("default"), "work": here.In("work"),
		"default elsewhere": there.In("default")} {
		folder := backend.ProfileHome(cfg)
		if folder != remoteHome(cfg) || folder != backend.ProfileHome(cfg) {
			t.Errorf("%s: the remote folder %q is not the same every time", name, folder)
		}
		if !strings.HasPrefix(folder, backend.Home+"/") || strings.Contains(strings.TrimPrefix(folder, backend.Home+"/"), "/") {
			t.Errorf("%s: the remote folder %q is not a folder of its own under %s", name, folder, backend.Home)
		}
		if folder == "~/.icebath" || strings.HasPrefix(folder, "~/.icebath/") {
			t.Errorf("%s: the remote folder %q is inside the host's own icebath folder", name, folder)
		}
		folders[name] = folder
	}
	for a, first := range folders {
		for b, second := range folders {
			if a != b && (first == second || strings.HasPrefix(second, first+"/")) {
				t.Errorf("%s keeps its files at %q, which holds the files of %s at %q", a, first, b, second)
			}
		}
	}
}

// TestTheTargetIsToldAsWritten verifies that targetOf resolves env vars for connection use while preserving ${NAME} syntax for display.
func TestTheTargetIsToldAsWritten(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	for _, variable := range []string{"TERMINAL_SSH_HOST", "TERMINAL_SSH_USER", "TERMINAL_SSH_PORT", "TERMINAL_SSH_KEY"} {
		t.Setenv(variable, "")
	}
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: terminalconfig.Key, Title: "Terminal"}})
	sshconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.ProfileDir("default"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_HOST", "10.9.8.7")
	t.Setenv("ICEBATH_TEST_USER", "deploy")
	t.Setenv("ICEBATH_TEST_PORT", "2222")
	for key, value := range map[string]string{sshconfig.Host: "${ICEBATH_TEST_HOST}", sshconfig.User: "${ICEBATH_TEST_USER}",
		sshconfig.Port: "${ICEBATH_TEST_PORT}"} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	target, err := targetOf(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if target.login() != "deploy@10.9.8.7" || target.port != 2222 {
		t.Fatalf("target.login() = %s, port = %d, want deploy@10.9.8.7:2222", target.login(), target.port)
	}
	if target.shown() != "${ICEBATH_TEST_USER}@${ICEBATH_TEST_HOST}" || target.shownPort != "${ICEBATH_TEST_PORT}" {
		t.Fatalf("target.shown() = %s, shownPort = %s, want ${ICEBATH_TEST_USER}@${ICEBATH_TEST_HOST} on ${ICEBATH_TEST_PORT}", target.shown(), target.shownPort)
	}
	// Unset variables in Port are reported by their unexpanded reference.
	if err := cfg.Set(sshconfig.Port, "${ICEBATH_TEST_MISSING}"); err != nil {
		t.Fatal(err)
	}
	_, err = targetOf(cfg)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_MISSING}") || !strings.Contains(err.Error(), "is not set") {
		t.Fatalf("expected error referencing unset variable for invalid port, got %v", err)
	}
}
