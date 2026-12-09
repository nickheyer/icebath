package security

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/security"
	toolsconfig "github.com/nickheyer/icebath/v2/internal/tools/config"
)

// Settings of the profile default with the tools settings registered: ICEBATH_REDACT_SECRETS set to env, and the profile's own file and
// the administrator's file holding own and pinned under tools, a key and a value as YAML writes them, nothing when empty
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

// A profile that shows phone numbers in replies has one low finding, which a repair puts right by masking them again. One whose
// administrator shows them has the finding with no repair, naming who decides
func TestPhoneNumbersShownInRepliesAreFoundAndPutRight(t *testing.T) {
	ctx := context.Background()
	if found, err := phones(ctx, profiled(t, "", "", "")); err != nil || len(found) != 0 {
		t.Fatalf("a profile that masks phone numbers has findings %+v, %v", found, err)
	}
	cfg := profiled(t, "", "redact_phone_numbers: false", "")
	found, err := phones(ctx, cfg)
	if err != nil || len(found) != 1 || found[0].Severity != security.Low || found[0].Repair == nil || found[0].Repairs == "" {
		t.Fatalf("a profile that shows phone numbers has findings %+v, %v", found, err)
	}
	if said, err := found[0].Repair(ctx); err != nil || said == "" {
		t.Fatalf("the repair said %q, %v", said, err)
	}
	if !cfg.GetBool(toolsconfig.RedactPhones) {
		t.Fatal("the repair left phone numbers shown")
	}
	if again, err := phones(ctx, cfg); err != nil || len(again) != 0 {
		t.Fatalf("after the repair the findings are %+v, %v", again, err)
	}
	pinned := profiled(t, "", "", "redact_phone_numbers: false")
	found, err = phones(ctx, pinned)
	if err != nil || len(found) != 1 || found[0].Repair != nil || found[0].Repairs != "" || !strings.HasPrefix(found[0].Fix, pinned.Pinner()) {
		t.Fatalf("a profile whose administrator shows phone numbers has findings %+v, %v", found, err)
	}
}

// A profile that shows the model its keys has one medium finding. Its own file is put right by a repair; a variable or the administrator
// that turns Redact off leaves the finding with no repair, naming the variable or who decides
func TestKeysShownToTheModelAreFoundAndPutRightWhereTheProfileCan(t *testing.T) {
	ctx := context.Background()
	if found, err := redact(ctx, profiled(t, "", "", "")); err != nil || len(found) != 0 {
		t.Fatalf("a profile that masks keys has findings %+v, %v", found, err)
	}
	cfg := profiled(t, "", "redact_secrets: false", "")
	found, err := redact(ctx, cfg)
	if err != nil || len(found) != 1 || found[0].Severity != security.Medium || found[0].Repair == nil || found[0].Repairs == "" {
		t.Fatalf("a profile that shows keys has findings %+v, %v", found, err)
	}
	if said, err := found[0].Repair(ctx); err != nil || said == "" {
		t.Fatalf("the repair said %q, %v", said, err)
	}
	if !cfg.GetBool(toolsconfig.RedactSecrets) {
		t.Fatal("the repair left keys shown")
	}
	found, err = redact(ctx, profiled(t, "false", "", ""))
	if err != nil || len(found) != 1 || found[0].Repair != nil || !strings.Contains(found[0].Fix, "ICEBATH_REDACT_SECRETS") {
		t.Fatalf("a profile whose environment shows keys has findings %+v, %v", found, err)
	}
	pinned := profiled(t, "", "", "redact_secrets: false")
	found, err = redact(ctx, pinned)
	if err != nil || len(found) != 1 || found[0].Repair != nil || found[0].Repairs != "" || !strings.HasPrefix(found[0].Fix, pinned.Pinner()) {
		t.Fatalf("a profile whose administrator shows keys has findings %+v, %v", found, err)
	}
}
