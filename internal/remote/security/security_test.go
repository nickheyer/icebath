package security

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/security"
)

// TestASavedServerOverPlainHTTPOnAnotherComputerIsAHighFinding verifies that only a saved server reached over plain HTTP on another
// computer is reported, without its password.
func TestASavedServerOverPlainHTTPOnAnotherComputerIsAHighFinding(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(filepath.Join(dir, "icebath"))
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
	rm := remote.New(cfg)
	c := checks{remote: rm}
	for address, flagged := range map[string]bool{
		"": false,
		"https://icebath:secret@icebath.example.com": false,
		"http://icebath:secret@127.0.0.1:7433":       false,
		"http://icebath:secret@192.168.1.20:7433":    true,
	} {
		if err := rm.Save("default", address); err != nil {
			t.Fatal(err)
		}
		found, err := c.cleartext(context.Background(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case !flagged && len(found) != 0:
			t.Errorf("findings for %q = %+v, want none", address, found)
		case flagged && (len(found) != 1 || found[0].Severity != security.High || strings.Contains(found[0].About, "secret") ||
			!strings.Contains(found[0].About, "http://192.168.1.20:7433") || !strings.Contains(found[0].Fix, "/server connect")):
			t.Errorf("findings for %q = %+v, want one high finding without the password", address, found)
		}
	}
}
