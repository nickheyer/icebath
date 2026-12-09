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

// TestScrubFollowsTheUpstreamScrub checks Scrub against the upstream 1Password scrub: term.StripANSI removes each whole sequence, any ESC
// that remains goes too, and both ends lose the whitespace Python trims, the separators U+001C to U+001F included.
func TestScrubFollowsTheUpstreamScrub(t *testing.T) {
	for in, want := range map[string]string{
		"": "",
		"\x1b[31m[ERROR]\x1b[0m item not found\n": "[ERROR] item not found",
		"\x1b]0;title":                "0;title",
		"\x1b]0;title\x07denied":      "denied",
		"secret ends\x1b":             "secret ends",
		"a\x1b\x01b":                  "a\x01b",
		"\x1c\x1f not signed in \x1e": "not signed in",
		"\u009b31mred":                "red",
	} {
		if got := Scrub(in); got != want {
			t.Errorf("%q scrubs to %q, want %q", in, got, want)
		}
	}
}

// TestQuotedCutsTheErrorTextOfOp checks the error text a failed op read quotes against the upstream read, _scrub(stderr)[:200]: Scrub
// runs first, so the trimmed white space and the escape sequences never count, and the first 200 characters of what is left stay.
func TestQuotedCutsTheErrorTextOfOp(t *testing.T) {
	long := strings.Repeat("é", 199) + "xy"
	for in, want := range map[string]string{
		"": "",
		"\x1b[31m[ERROR]\x1b[0m item not found\n": "[ERROR] item not found",
		long:                       strings.Repeat("é", 199) + "x",
		" \n\x1c" + long + " tail": strings.Repeat("é", 199) + "x",
		"\x1b[1m" + strings.Repeat("a", 200) + "\x1b[0m": strings.Repeat("a", 200),
		strings.Repeat("b", 199) + " \x1b[0mc":           strings.Repeat("b", 199) + " ",
	} {
		if got := Quoted(in); got != want {
			t.Errorf("%q is quoted as %q, want %q", in, got, want)
		}
	}
	if got := Quoted(strings.Repeat("z", 5000)); len([]rune(got)) != ErrorChars {
		t.Errorf("a long error is quoted with %d characters, want %d", len([]rune(got)), ErrorChars)
	}
}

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
	// icebath looks for the program at the read form of the setting, and shows the user the written form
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
