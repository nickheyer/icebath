package bitwarden

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	bitwardenconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/config"
	bitwardenpackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/packages"
	bitwardensecrets "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/bitwarden/secrets"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/security"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

func bitwardenSecurityFixture(t *testing.T, binDir string) (*config.Config, checks) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission audit requires Unix file modes")
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("PATH", binDir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	pkgs := packages.New(cfg)
	bitwardenpackages.Register(&pkgs.Registry)
	sec := secrets.New(cfg)
	vaultconfig.Register(cfg)
	bitwardenconfig.Register(cfg)
	store := bitwardensecrets.Register(&sec.Registry, &pkgs.Registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(bitwardenconfig.VaultEnabled, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg, checks{store: store}
}

func writeTool(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func findingKeys(findings []security.Finding) []string {
	keys := make([]string, len(findings))
	for i, f := range findings {
		keys[i] = f.Key
	}
	return keys
}

func TestReachAuditFindsWritableBitwardenBinaries(t *testing.T) {
	t.Run("vault on with world-writable bw on PATH reports bw-file", func(t *testing.T) {
		binDir := t.TempDir()
		writeTool(t, filepath.Join(binDir, "bw"), 0o777)
		cfg, c := bitwardenSecurityFixture(t, binDir)
		if err := cfg.Set(bitwardenconfig.VaultEnabled, true); err != nil {
			t.Fatal(err)
		}
		findings, err := c.reach(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"bw-file"}) {
			t.Fatalf("finding keys = %v, want [bw-file]", got)
		}
	})

	t.Run("secrets store on with world-writable bws on PATH reports bws-file", func(t *testing.T) {
		binDir := t.TempDir()
		writeTool(t, filepath.Join(binDir, "bws"), 0o777)
		cfg, c := bitwardenSecurityFixture(t, binDir)
		if err := cfg.Set(bitwardenconfig.Enabled, true); err != nil {
			t.Fatal(err)
		}
		findings, err := c.reach(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"bws-file"}) {
			t.Fatalf("finding keys = %v, want [bws-file]", got)
		}
	})

	t.Run("bw in world-writable folder reports bw-folder", func(t *testing.T) {
		openDir := filepath.Join(t.TempDir(), "open-bin")
		if err := os.Mkdir(openDir, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(openDir, 0o777); err != nil {
			t.Fatal(err)
		}
		writeTool(t, filepath.Join(openDir, "bw"), 0o755)
		cfg, c := bitwardenSecurityFixture(t, openDir)
		if err := cfg.Set(bitwardenconfig.VaultEnabled, true); err != nil {
			t.Fatal(err)
		}
		findings, err := c.reach(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"bw-folder"}) {
			t.Fatalf("finding keys = %v, want [bw-folder]", got)
		}
	})

	t.Run("vault off reports nothing for bw", func(t *testing.T) {
		binDir := t.TempDir()
		writeTool(t, filepath.Join(binDir, "bw"), 0o777)
		cfg, c := bitwardenSecurityFixture(t, binDir)
		findings, err := c.reach(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 0 {
			t.Fatalf("finding keys = %v, want none", findingKeys(findings))
		}
	})
}
