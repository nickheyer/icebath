package secrets

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	onepasswordconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/secrets/onepassword/config"
	"github.com/nickheyer/icebath/v2/internal/secrets"
	vaultconfig "github.com/nickheyer/icebath/v2/internal/vault/config"
)

func TestValidateSaysReferencesAsWritten(t *testing.T) {
	valid, warnings := Validate(map[string]string{"API_KEY": "op://vault/item/field", "BROKEN": "vault/item"},
		map[string]string{"API_KEY": "op://${OP_TEST_VAULT}/item/field", "BROKEN": "${OP_TEST_BROKEN}"})
	if !reflect.DeepEqual(valid, map[string]string{"API_KEY": "op://vault/item/field"}) {
		t.Fatalf("the valid references are %v", valid)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"${OP_TEST_BROKEN}"`) || strings.Contains(warnings[0], "vault/item") {
		t.Fatalf("the warnings are %v", warnings)
	}
}

func TestReadFailuresSayReferencesAsWritten(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in for op is a shell script")
	}
	op := filepath.Join(t.TempDir(), "op")
	if err := os.WriteFile(op, []byte("#!/bin/sh\necho 'no such item' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, warnings, err := (&Store{}).Pull(context.Background(), Pull{References: map[string]string{"API_KEY": "op://vault/item/field"},
		Written: map[string]string{"API_KEY": "op://${OP_TEST_VAULT}/item/field"}, Binary: op, Env: map[string]string{}})
	if err != nil || len(got) != 0 {
		t.Fatalf("the pull gave %v, %v", got, err)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], "op://${OP_TEST_VAULT}/item/field") ||
		strings.Contains(warnings[0], "op://vault/") {
		t.Fatalf("the read failed with %v", warnings)
	}
}

func TestSettingsAreReadAndShown(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("OP_TEST_VAULT", "Private")
	t.Setenv("OP_TEST_PROGRAM", filepath.Join(dir, "no-such-op"))
	cfg := config.New(dir)
	host := secrets.New(cfg)
	vaultconfig.Register(cfg)
	onepasswordconfig.Register(cfg)
	registry := &secrets.Registry{}
	store := Register(registry)
	host.Register(registry)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	text := "secrets:\n  onepassword:\n    enabled: true\n    binary_path: ${OP_TEST_PROGRAM}\n    env:\n" +
		"      API_KEY: op://${OP_TEST_VAULT}/OpenAI/credential\n"
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	if got := References(cfg); !reflect.DeepEqual(got, map[string]string{"API_KEY": "op://Private/OpenAI/credential"}) {
		t.Fatalf("the references read as %v", got)
	}
	if got := WrittenReferences(cfg); !reflect.DeepEqual(got, map[string]string{"API_KEY": "op://${OP_TEST_VAULT}/OpenAI/credential"}) {
		t.Fatalf("the references are shown as %v", got)
	}
	// The program is looked for where the setting reads, and a person is told of it as the setting is written
	if read, written := Pinned(cfg); read != filepath.Join(dir, "no-such-op") || written != "${OP_TEST_PROGRAM}" {
		t.Fatalf("the program pinned reads %q and is written %q", read, written)
	}
	fetch := secrets.Fetch{Config: cfg.Plain(), Env: map[string]string{}}
	if short, sentence := store.Needs(context.Background(), fetch); short != "Needs the op program" ||
		!strings.Contains(sentence, "${OP_TEST_PROGRAM}") {
		t.Fatalf("1Password says it needs %q: %q", short, sentence)
	}
	if result := store.Fetch(context.Background(), fetch); !strings.Contains(result.Error, "${OP_TEST_PROGRAM}") {
		t.Fatalf("the fetch failed with %q", result.Error)
	}
}
