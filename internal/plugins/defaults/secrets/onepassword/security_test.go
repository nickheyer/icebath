package onepassword

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	onepasswordconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/lotekrelay/icebath/v2/internal/secrets"
	"github.com/lotekrelay/icebath/v2/internal/security"
	vaultconfig "github.com/lotekrelay/icebath/v2/internal/vault/config"
)

func onePasswordSecurityConfig(t *testing.T, binDir string) *config.Config {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX permission audit requires Unix file modes")
	}
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("PATH", binDir)
	cfg := config.New(filepath.Join(dir, "icebath"))
	secrets.New(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(onepasswordconfig.VaultEnabled, false); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

func writeBinary(t *testing.T, path string, mode os.FileMode) {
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

func TestProgramAuditFindsWritableOpOnPathAndConfigured(t *testing.T) {
	binDir := t.TempDir()
	opPath := filepath.Join(binDir, "op")
	writeBinary(t, opPath, 0o777)

	t.Run("secrets on with unset program reports keys-file", func(t *testing.T) {
		cfg := onePasswordSecurityConfig(t, binDir)
		if err := cfg.Set(onepasswordconfig.Enabled, true); err != nil {
			t.Fatal(err)
		}
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"keys-file"}) {
			t.Fatalf("finding keys = %v, want [keys-file]", got)
		}
	})

	t.Run("vault on with unset program reports vault-file", func(t *testing.T) {
		cfg := onePasswordSecurityConfig(t, binDir)
		if err := cfg.Set(onepasswordconfig.VaultEnabled, true); err != nil {
			t.Fatal(err)
		}
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"vault-file"}) {
			t.Fatalf("finding keys = %v, want [vault-file]", got)
		}
	})

	t.Run("both on with same program checks file once", func(t *testing.T) {
		cfg := onePasswordSecurityConfig(t, binDir)
		if err := cfg.Set(onepasswordconfig.Enabled, true); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set(onepasswordconfig.VaultEnabled, true); err != nil {
			t.Fatal(err)
		}
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"keys-file"}) {
			t.Fatalf("finding keys = %v, want [keys-file]", got)
		}
	})

	t.Run("both on with distinct programs reports one finding per key", func(t *testing.T) {
		vaultOp := filepath.Join(binDir, "op-vault")
		writeBinary(t, vaultOp, 0o777)
		cfg := onePasswordSecurityConfig(t, binDir)
		if err := cfg.Set(onepasswordconfig.Enabled, true); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set(onepasswordconfig.VaultEnabled, true); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set(onepasswordconfig.VaultBinary, vaultOp); err != nil {
			t.Fatal(err)
		}
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"keys-file", "vault-file"}) {
			t.Fatalf("finding keys = %v, want [keys-file vault-file]", got)
		}
	})

	t.Run("configured bare name resolves on PATH", func(t *testing.T) {
		altOp := filepath.Join(binDir, "op-custom")
		writeBinary(t, altOp, 0o777)
		cfg := onePasswordSecurityConfig(t, binDir)
		if err := cfg.Set(onepasswordconfig.Enabled, true); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set(onepasswordconfig.Binary, "op-custom"); err != nil {
			t.Fatal(err)
		}
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := findingKeys(findings); !slices.Equal(got, []string{"keys-file"}) {
			t.Fatalf("finding keys = %v, want [keys-file]", got)
		}
	})

	t.Run("configured non-executable path reports nothing", func(t *testing.T) {
		plain := filepath.Join(binDir, "op-plain")
		writeBinary(t, plain, 0o666)
		cfg := onePasswordSecurityConfig(t, binDir)
		if err := cfg.Set(onepasswordconfig.Enabled, true); err != nil {
			t.Fatal(err)
		}
		if err := cfg.Set(onepasswordconfig.Binary, plain); err != nil {
			t.Fatal(err)
		}
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 0 {
			t.Fatalf("finding keys = %v, want none", findingKeys(findings))
		}
	})

	t.Run("disabled uses report nothing", func(t *testing.T) {
		cfg := onePasswordSecurityConfig(t, binDir)
		findings, err := program(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		if len(findings) != 0 {
			t.Fatalf("finding keys = %v, want none", findingKeys(findings))
		}
	})
}
