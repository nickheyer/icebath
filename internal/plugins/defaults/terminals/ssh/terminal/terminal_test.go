package terminal

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	sshconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/ssh/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// The machine commands run on is reached at what its variables name, and told as the settings write it, ${NAME} and all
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
		t.Fatalf("commands reach %s on port %d", target.login(), target.port)
	}
	if target.shown() != "${ICEBATH_TEST_USER}@${ICEBATH_TEST_HOST}" || target.shownPort != "${ICEBATH_TEST_PORT}" {
		t.Fatalf("the target is told as %s on port %s", target.shown(), target.shownPort)
	}
	// A port whose variable is not set is said as it is written, with the variable that is not set
	if err := cfg.Set(sshconfig.Port, "${ICEBATH_TEST_MISSING}"); err != nil {
		t.Fatal(err)
	}
	_, err = targetOf(cfg)
	if err == nil || !strings.Contains(err.Error(), "${ICEBATH_TEST_MISSING}") || !strings.Contains(err.Error(), "is not set") {
		t.Fatalf("a port that is no number says %v", err)
	}
}
