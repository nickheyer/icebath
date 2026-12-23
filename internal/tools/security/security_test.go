package security

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/security"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// profiled creates a test config for the default profile with optional env, user, and managed tool settings.
func profiled(t *testing.T, env, own, pinned string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	managed := filepath.Join(dir, "managed")
	t.Setenv(config.ManagedDirEnv, managed)
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("ICEBATH_REDACT_SECRETS", env)
	cfg := config.New(dir)
	toolsconfig.Register(cfg, func() []config.Option { return nil }, nil, nil)
	for folder, text := range map[string]string{cfg.ProfileDir("default"): own, managed: pinned} {
		if text == "" {
			continue
		}
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(folder, "config.yaml"), []byte("tools:\n  "+text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	return cfg
}

// Verify phone-number redaction findings, auto-repair, and non-repairable managed overrides.
func TestPhoneNumbersShownInRepliesAreFoundAndPutRight(t *testing.T) {
	ctx := context.Background()
	if found, err := phones(ctx, profiled(t, "", "", "")); err != nil || len(found) != 0 {
		t.Fatalf("expected no findings when phone redaction is enabled, got %+v, %v", found, err)
	}
	cfg := profiled(t, "", "redact_phone_numbers: false", "")
	found, err := phones(ctx, cfg)
	if err != nil || len(found) != 1 || found[0].Severity != security.Low || found[0].Repair == nil || found[0].Repairs == "" {
		t.Fatalf("expected one low repairable finding, got %+v, %v", found, err)
	}
	if said, err := found[0].Repair(ctx); err != nil || said == "" {
		t.Fatalf("unexpected repair output %q, %v", said, err)
	}
	if !cfg.GetBool(toolsconfig.RedactPhones) {
		t.Fatal("repair did not enable phone redaction")
	}
	if again, err := phones(ctx, cfg); err != nil || len(again) != 0 {
		t.Fatalf("expected no findings after repair, got %+v, %v", again, err)
	}
	pinned := profiled(t, "", "", "redact_phone_numbers: false")
	found, err = phones(ctx, pinned)
	if err != nil || len(found) != 1 || found[0].Repair != nil || found[0].Repairs != "" || !strings.HasPrefix(found[0].Fix, pinned.Pinner()) {
		t.Fatalf("expected non-repairable managed finding, got %+v, %v", found, err)
	}
}

// Verify secret redaction findings, auto-repair, and non-repairable env or managed overrides.
func TestKeysShownToTheModelAreFoundAndPutRightWhereTheProfileCan(t *testing.T) {
	ctx := context.Background()
	if found, err := redact(ctx, profiled(t, "", "", "")); err != nil || len(found) != 0 {
		t.Fatalf("expected no findings when secret redaction is enabled, got %+v, %v", found, err)
	}
	cfg := profiled(t, "", "redact_secrets: false", "")
	found, err := redact(ctx, cfg)
	if err != nil || len(found) != 1 || found[0].Severity != security.Medium || found[0].Repair == nil || found[0].Repairs == "" {
		t.Fatalf("expected one medium repairable finding, got %+v, %v", found, err)
	}
	if said, err := found[0].Repair(ctx); err != nil || said == "" {
		t.Fatalf("unexpected repair output %q, %v", said, err)
	}
	if !cfg.GetBool(toolsconfig.RedactSecrets) {
		t.Fatal("repair did not enable secret redaction")
	}
	found, err = redact(ctx, profiled(t, "false", "", ""))
	if err != nil || len(found) != 1 || found[0].Repair != nil || !strings.Contains(found[0].Fix, "ICEBATH_REDACT_SECRETS") {
		t.Fatalf("expected non-repairable env finding, got %+v, %v", found, err)
	}
	pinned := profiled(t, "", "", "redact_secrets: false")
	found, err = redact(ctx, pinned)
	if err != nil || len(found) != 1 || found[0].Repair != nil || found[0].Repairs != "" || !strings.HasPrefix(found[0].Fix, pinned.Pinner()) {
		t.Fatalf("expected non-repairable managed finding, got %+v, %v", found, err)
	}
}
