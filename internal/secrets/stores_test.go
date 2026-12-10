package secrets

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	secretsconfig "github.com/nickheyer/icebath/v2/internal/secrets/config"
)

// keeper is a test mapped store using keeper:// references.
type keeper struct{}

func (keeper) Spec() Spec {
	return Spec{Name: "keeper", Label: "Keeper", Short: "Keeper", Shape: Mapped, Scheme: "keeper", Example: "keeper://vault/key",
		TokenSetting: "token_env", TokenEnv: "KEEPER_TOKEN", Hints: map[Failure]string{AuthFailed: "Put a new token in {token_env}."}}
}

func (keeper) Fetch(context.Context, Fetch) Result { return Result{Secrets: map[string]string{}} }

// keeperSection defines config settings for the test keeper store.
var keeperSection = config.Section{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper",
	Settings: []config.Setting{
		{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
		{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "KEEPER_TOKEN"},
		{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
	}}

// stores creates a test Secrets host and config populated with text.
func stores(t *testing.T, text string) (*Secrets, *config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	h := New(cfg)
	cfg.Register(config.Sections{keeperSection})
	h.Register(Sources{keeper{}})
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
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return h, cfg, path
}

func file(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// keeping contains sample keeper store YAML with references and comments.
const keeping = "secrets:\n  sources:\n    # asked first\n    - keeper\n  keeper:\n    enabled: true\n" +
	"    token_env: ${KEEPER_TOKEN_NAME}\n    env:\n      # the first\n      API_KEY: keeper://${KEEPER_VAULT}/api\n" +
	"      OTHER: keeper://plain/other\n"

func TestStoresAreShownAsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	t.Setenv("REAL_TOKEN", "a-token-never-shown")
	h, cfg, _ := stores(t, keeping)
	spec := keeper{}.Spec()
	// Fetch helpers expand ${NAME} variables, while display helpers preserve written syntax.
	if got := h.Bindings(cfg, "keeper"); !reflect.DeepEqual(got, map[string]string{"API_KEY": "keeper://prod/api",
		"OTHER": "keeper://plain/other"}) {
		t.Fatalf("got bindings %v", got)
	}
	if got := h.WrittenBindings(cfg, "keeper"); !reflect.DeepEqual(got, map[string]string{"API_KEY": "keeper://${KEEPER_VAULT}/api",
		"OTHER": "keeper://plain/other"}) {
		t.Fatalf("got written bindings %v", got)
	}
	if got := h.TokenEnv(cfg, spec); got != "REAL_TOKEN" {
		t.Fatalf("got token env %s", got)
	}
	if got := h.WrittenTokenEnv(cfg, spec); got != "${KEEPER_TOKEN_NAME}" {
		t.Fatalf("got written token env %s", got)
	}
	// State exposes the unexpanded token env name while checking whether the expanded env var is set.
	state := h.State(context.Background(), cfg, keeper{})
	if state.TokenEnv != "${KEEPER_TOKEN_NAME}" || !state.TokenSet || !state.On || state.Fills != 2 {
		t.Fatalf("got state %+v", state)
	}
	// Remedy hints preserve the unexpanded token env syntax.
	if got := h.Remedy(cfg, spec, AuthFailed); got != "Put a new token in ${KEEPER_TOKEN_NAME}." {
		t.Fatalf("got remedy %q", got)
	}
}

func TestUnknownStoresAreLoggedAsWritten(t *testing.T) {
	t.Setenv("KEEPER_GONE", "gone")
	h, cfg, _ := stores(t, "secrets:\n  sources:\n    - keeper\n    - ${KEEPER_GONE}\n")
	var logged bytes.Buffer
	before := log.Logger
	log.Logger = zerolog.New(&logged).Level(zerolog.InfoLevel)
	defer func() { log.Logger = before }()
	if got := h.Ordered(cfg); len(got) != 1 || got[0].Spec().Name != "keeper" {
		t.Fatalf("got ordered stores %v", got)
	}
	if !strings.Contains(logged.String(), "${KEEPER_GONE}") || strings.Contains(logged.String(), "unknown source: gone") {
		t.Fatalf("got unknown store log %s", logged.String())
	}
}

func TestBindKeepsWhatIsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Re-binding the exact written reference leaves the file untouched.
	if err := h.Bind(cfg, "keeper", "API_KEY", "keeper://${KEEPER_VAULT}/api"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("unexpected file change:\n%s", got)
	}
	// Updating one reference modifies only that entry while keeping written syntax.
	if err := h.Bind(cfg, "keeper", "OTHER", "keeper://${KEEPER_VAULT}/other"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "OTHER: keeper://plain/other", "OTHER: keeper://${KEEPER_VAULT}/other", 1)
	if got := file(t, path); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	// Bind validates the expanded reference while reporting errors with the written text.
	t.Setenv("KEEPER_WHOLE", "keeper://vault/whole")
	if err := h.Bind(cfg, "keeper", "WHOLE", "${KEEPER_WHOLE}"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("secrets.keeper.env.WHOLE"); got != "${KEEPER_WHOLE}" {
		t.Fatalf("got stored reference %v", got)
	}
	err := h.Bind(cfg, "keeper", "UNSET", "${KEEPER_UNSET_REFERENCE}")
	if err == nil || !strings.Contains(err.Error(), `"${KEEPER_UNSET_REFERENCE}"`) {
		t.Fatalf("expected error quoting written reference, got %v", err)
	}
}

func TestRenameKeepsTheVariable(t *testing.T) {
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Renaming a variable invalidates cached store values for the next read.
	h.Export(cfg, "keeper", map[string]string{"API_KEY": "a-value"})
	if err := cfg.Rename("secrets.keeper.env.API_KEY", "NEW_KEY"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      API_KEY:", "      NEW_KEY:", 1); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	h.mu.Lock()
	kept := h.scopes[cfg.Profile()]
	h.mu.Unlock()
	if kept == nil || !kept.stale.Load() {
		t.Fatal("cached store values were not marked stale after rename")
	}
	// Reject invalid names, collisions, and non-variable keys.
	for _, rename := range [][2]string{{"secrets.keeper.env.NEW_KEY", "1BAD"}, {"secrets.keeper.env.NEW_KEY", "OTHER"},
		{"secrets.keeper.token_env", "other_env"}, {"secrets.keeper", "elsewhere"}, {"secrets.sources", "order"}} {
		if err := cfg.Rename(rename[0], rename[1]); err == nil {
			t.Fatalf("expected error renaming %s to %s", rename[0], rename[1])
		}
	}
	if got, want := file(t, path), strings.Replace(before, "      API_KEY:", "      NEW_KEY:", 1); got != want {
		t.Fatalf("rejected rename modified file:\n%s", got)
	}
}

func TestRenameAndFixInOneSave(t *testing.T) {
	_, cfg, path := stores(t, keeping+"      BROKEN: ${KEEPER_NOT_SET}\n")
	before := file(t, path)
	// Allow renaming a variable with an unresolved reference and fixing its reference in a subsequent write.
	if err := cfg.Rename("secrets.keeper.env.BROKEN", "FIXED"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change("secrets.keeper.env.FIXED", "keeper://vault/fixed"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "      BROKEN: ${KEEPER_NOT_SET}\n", "      FIXED: keeper://vault/fixed\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
}

func TestRenameThroughTheSettings(t *testing.T) {
	_, cfg, path := stores(t, keeping+"      BROKEN: ${KEEPER_NOT_SET}\n")
	before := file(t, path)
	_, setting, ok := cfg.Setting(secretsconfig.Of("keeper", secretsconfig.Env))
	if !ok {
		t.Fatal("store env setting not registered")
	}
	// Sending the binding table with one key renamed edits that entry in place even if its reference is unset.
	listed, _ := cfg.Listed(setting).(map[string]any)
	listed["RENAMED"] = listed["BROKEN"]
	delete(listed, "BROKEN")
	if err := cfg.Plan(setting, "", setting.Key, listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      BROKEN:", "      RENAMED:", 1); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	// New references are validated as expanded, both in tables and as individual keys.
	listed["NEW"] = "${KEEPER_OTHER_NOT_SET}"
	if err := cfg.Refused(setting.Key, listed); err == nil {
		t.Fatal("expected rejection of invalid new reference")
	}
}

func TestChecksJudgeReferencesAsTheyRead(t *testing.T) {
	_, cfg, _ := stores(t, keeping)
	t.Setenv("KEEPER_REFERENCE", "keeper://vault/key")
	t.Setenv("KEEPER_NAME", "GOOD_NAME")
	t.Setenv("KEEPER_BAD_NAME", "not a name")
	for _, write := range []struct {
		key   string
		value any
		ok    bool
	}{
		{"secrets.keeper.env.FROM_VARIABLE", "${KEEPER_REFERENCE}", true},
		{"secrets.keeper.env.UNSET", "${KEEPER_NOT_SET}", false},
		{"secrets.keeper.env.ELSEWHERE", "op://vault/key", false},
		{"secrets.keeper.token_env", "${KEEPER_NAME}", true},
		{"secrets.keeper.token_env", "${KEEPER_BAD_NAME}", false},
		// Validate nested store tables recursively.
		{"secrets.keeper", map[string]any{"env": map[string]any{"PLAIN": "plain"}}, false},
		{"secrets", map[string]any{"keeper": map[string]any{"token_env": "${KEEPER_BAD_NAME}"}}, false},
		{"secrets", map[string]any{"keeper": map[string]any{"env": map[string]any{"GOOD": "keeper://a/b"}}}, true},
	} {
		if err := cfg.Refused(write.key, write.value); (err == nil) != write.ok {
			t.Fatalf("%s=%v returned unexpected error %v", write.key, write.value, err)
		}
	}
}

func TestSaveWritesWhatChanged(t *testing.T) {
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Unchanged written values and nil removals for absent keys leave the file untouched.
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: true},
		Saved{Key: "secrets.keeper.token_env", Value: "${KEEPER_TOKEN_NAME}"}, Saved{Key: "secrets.preserve_existing", Value: nil}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("unexpected file change:\n%s", got)
	}
	// Valid changes update only the changed key; invalid saves abort atomically.
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: true},
		Saved{Key: "secrets.keeper.token_env", Value: "OTHER_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "token_env: ${KEEPER_TOKEN_NAME}", "token_env: OTHER_TOKEN", 1)
	if got := file(t, path); got != want {
		t.Fatalf("got file\n%s\nwant\n%s", got, want)
	}
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: false},
		Saved{Key: "secrets.keeper.token_env", Value: "not a name"}); err == nil {
		t.Fatal("expected error for invalid token_env")
	}
	if got := file(t, path); got != want {
		t.Fatalf("rejected save modified file:\n%s", got)
	}
	// Reordering with the existing order is a no-op.
	if err := h.Reorder(cfg, []string{"keeper"}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != want {
		t.Fatalf("unexpected file change after no-op reorder:\n%s", got)
	}
}

// Verify that CredentialEnv returns the expanded credential variable name for each store.
func TestCredentialEnvExcludesStoreCredentials(t *testing.T) {
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	h, cfg, _ := stores(t, keeping)
	if got := h.CredentialEnv(cfg); !reflect.DeepEqual(got, []string{"REAL_TOKEN"}) {
		t.Fatalf("got credentials %q, want [REAL_TOKEN]", got)
	}
	h, cfg, _ = stores(t, "")
	if got := h.CredentialEnv(cfg); !reflect.DeepEqual(got, []string{"KEEPER_TOKEN"}) {
		t.Fatalf("got credentials %q, want [KEEPER_TOKEN]", got)
	}
}
