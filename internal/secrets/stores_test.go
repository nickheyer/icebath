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

// A store that fills named variables from keeper:// references, with a credential whose variable its section names. It is never fetched
type keeper struct{}

func (keeper) Spec() Spec {
	return Spec{Name: "keeper", Label: "Keeper", Short: "Keeper", Shape: Mapped, Scheme: "keeper", Example: "keeper://vault/key",
		TokenSetting: "token_env", TokenEnv: "KEEPER_TOKEN", Hints: map[Failure]string{AuthFailed: "Put a new token in {token_env}."}}
}

func (keeper) Fetch(context.Context, Fetch) Result { return Result{Secrets: map[string]string{}} }

// Section of the store, as a plugin of a store declares its own
var keeperSection = config.Section{Key: secretsconfig.Section("keeper"), Parent: secretsconfig.Key, Title: "Keeper",
	Settings: []config.Setting{
		{Key: secretsconfig.Of("keeper", secretsconfig.Enabled), Title: "Load", Default: false},
		{Key: secretsconfig.Of("keeper", "token_env"), Title: "Token", Default: "KEEPER_TOKEN"},
		{Key: secretsconfig.Of("keeper", secretsconfig.Env), Title: "Variables", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Reference", Default: ""}}}},
	}}

// The stores of a profile whose settings file holds the text, written once as icebath writes it so a write after it changes only what it
// writes. The stores, the settings and the path of the file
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

// A store with a variable bound by reference, a literal one, the variable of its credential named by reference, and comments
const keeping = "secrets:\n  sources:\n    # asked first\n    - keeper\n  keeper:\n    enabled: true\n" +
	"    token_env: ${KEEPER_TOKEN_NAME}\n    env:\n      # the first\n      API_KEY: keeper://${KEEPER_VAULT}/api\n" +
	"      OTHER: keeper://plain/other\n"

func TestStoresAreShownAsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	t.Setenv("REAL_TOKEN", "a-token-never-shown")
	h, cfg, _ := stores(t, keeping)
	spec := keeper{}.Spec()
	// What a fetch reads stands for the variables, what a user is shown keeps them
	if got := h.Bindings(cfg, "keeper"); !reflect.DeepEqual(got, map[string]string{"API_KEY": "keeper://prod/api",
		"OTHER": "keeper://plain/other"}) {
		t.Fatalf("the bindings read as %v", got)
	}
	if got := h.WrittenBindings(cfg, "keeper"); !reflect.DeepEqual(got, map[string]string{"API_KEY": "keeper://${KEEPER_VAULT}/api",
		"OTHER": "keeper://plain/other"}) {
		t.Fatalf("the bindings are shown as %v", got)
	}
	if got := h.TokenEnv(cfg, spec); got != "REAL_TOKEN" {
		t.Fatalf("the credential is read from %s", got)
	}
	if got := h.WrittenTokenEnv(cfg, spec); got != "${KEEPER_TOKEN_NAME}" {
		t.Fatalf("the variable of the credential is shown as %s", got)
	}
	// How the store stands names the variable as written, and finds the credential by the variable it reads
	state := h.State(context.Background(), cfg, keeper{})
	if state.TokenEnv != "${KEEPER_TOKEN_NAME}" || !state.TokenSet || !state.On || state.Fills != 2 {
		t.Fatalf("the store stands as %+v", state)
	}
	// The fix of a failure says the variable as written
	if got := h.Remedy(cfg, spec, AuthFailed); got != "Put a new token in ${KEEPER_TOKEN_NAME}." {
		t.Fatalf("the fix reads %q", got)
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
		t.Fatalf("the stores are ordered as %v", got)
	}
	if !strings.Contains(logged.String(), "${KEEPER_GONE}") || strings.Contains(logged.String(), "unknown source: gone") {
		t.Fatalf("the unknown store is logged as %s", logged.String())
	}
}

func TestBindKeepsWhatIsWritten(t *testing.T) {
	t.Setenv("KEEPER_VAULT", "prod")
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// A reference sent back as it is shown leaves the file as it is
	if err := h.Bind(cfg, "keeper", "API_KEY", "keeper://${KEEPER_VAULT}/api"); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("bound as it is written, the file reads\n%s", got)
	}
	// A new reference is that variable alone, as it was typed
	if err := h.Bind(cfg, "keeper", "OTHER", "keeper://${KEEPER_VAULT}/other"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "OTHER: keeper://plain/other", "OTHER: keeper://${KEEPER_VAULT}/other", 1)
	if got := file(t, path); got != want {
		t.Fatalf("bound again, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A reference is judged as it reads: one that reads as a reference of the store is taken, one that reads as anything else is refused,
	// said as it is written
	t.Setenv("KEEPER_WHOLE", "keeper://vault/whole")
	if err := h.Bind(cfg, "keeper", "WHOLE", "${KEEPER_WHOLE}"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("secrets.keeper.env.WHOLE"); got != "${KEEPER_WHOLE}" {
		t.Fatalf("the reference is kept as %v", got)
	}
	err := h.Bind(cfg, "keeper", "UNSET", "${KEEPER_UNSET_REFERENCE}")
	if err == nil || !strings.Contains(err.Error(), `"${KEEPER_UNSET_REFERENCE}"`) {
		t.Fatalf("a reference that reads as nothing of the store was taken: %v", err)
	}
}

func TestRenameKeepsTheVariable(t *testing.T) {
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// What the stores supplied is forgotten once a variable is renamed, so the next read fetches them again
	h.Export(cfg, "keeper", map[string]string{"API_KEY": "a-value"})
	if err := cfg.Rename("secrets.keeper.env.API_KEY", "NEW_KEY"); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      API_KEY:", "      NEW_KEY:", 1); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	h.mu.Lock()
	kept := h.scopes[cfg.Profile()]
	h.mu.Unlock()
	if kept == nil || !kept.stale.Load() {
		t.Fatal("what the stores supplied under the old name was kept without asking for a new fetch")
	}
	// A name no variable can have, a name another variable has, and anything of the stores but a variable are refused
	for _, rename := range [][2]string{{"secrets.keeper.env.NEW_KEY", "1BAD"}, {"secrets.keeper.env.NEW_KEY", "OTHER"},
		{"secrets.keeper.token_env", "other_env"}, {"secrets.keeper", "elsewhere"}, {"secrets.sources", "order"}} {
		if err := cfg.Rename(rename[0], rename[1]); err == nil {
			t.Fatalf("renamed %s to %s", rename[0], rename[1])
		}
	}
	if got, want := file(t, path), strings.Replace(before, "      API_KEY:", "      NEW_KEY:", 1); got != want {
		t.Fatalf("a refused rename changed the file:\n%s", got)
	}
}

func TestRenameAndFixInOneSave(t *testing.T) {
	_, cfg, path := stores(t, keeping+"      BROKEN: ${KEEPER_NOT_SET}\n")
	before := file(t, path)
	// A variable whose reference reads as nothing of the store is renamed as it is, and its reference fixed by the write after it, as the
	// settings make a save that renames an entry and changes it
	if err := cfg.Rename("secrets.keeper.env.BROKEN", "FIXED"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Change("secrets.keeper.env.FIXED", "keeper://vault/fixed"); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "      BROKEN: ${KEEPER_NOT_SET}\n", "      FIXED: keeper://vault/fixed\n", 1)
	if got := file(t, path); got != want {
		t.Fatalf("renamed and fixed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestRenameThroughTheSettings(t *testing.T) {
	_, cfg, path := stores(t, keeping+"      BROKEN: ${KEEPER_NOT_SET}\n")
	before := file(t, path)
	_, setting, ok := cfg.Setting(secretsconfig.Of("keeper", secretsconfig.Env))
	if !ok {
		t.Fatal("the variables of the store are not declared")
	}
	// The table sent as it is listed with one name changed, as the page of the variables renames one, is that one renamed in place, though
	// it holds a reference this environment does not set
	listed, _ := cfg.Listed(setting).(map[string]any)
	listed["RENAMED"] = listed["BROKEN"]
	delete(listed, "BROKEN")
	if err := cfg.Plan(setting, "", setting.Key, listed, listed, listed).Keep(); err != nil {
		t.Fatal(err)
	}
	if got, want := file(t, path), strings.Replace(before, "      BROKEN:", "      RENAMED:", 1); got != want {
		t.Fatalf("renamed through the settings, the file reads\n%s\nrather than\n%s", got, want)
	}
	// A reference the settings do not hold yet is judged as it reads, in a table as on its own
	listed["NEW"] = "${KEEPER_OTHER_NOT_SET}"
	if err := cfg.Refused(setting.Key, listed); err == nil {
		t.Fatal("a new reference that reads as nothing of the store was taken")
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
		// A table of a store's settings is checked part by part
		{"secrets.keeper", map[string]any{"env": map[string]any{"PLAIN": "plain"}}, false},
		{"secrets", map[string]any{"keeper": map[string]any{"token_env": "${KEEPER_BAD_NAME}"}}, false},
		{"secrets", map[string]any{"keeper": map[string]any{"env": map[string]any{"GOOD": "keeper://a/b"}}}, true},
	} {
		if err := cfg.Refused(write.key, write.value); (err == nil) != write.ok {
			t.Fatalf("%s of %v was judged %v", write.key, write.value, err)
		}
	}
}

func TestSaveWritesWhatChanged(t *testing.T) {
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	h, cfg, path := stores(t, keeping)
	before := file(t, path)
	// Settings sent as they are written, and one taken out that the file holds nothing of, leave the file as it is
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: true},
		Saved{Key: "secrets.keeper.token_env", Value: "${KEEPER_TOKEN_NAME}"}, Saved{Key: "secrets.preserve_existing", Value: nil}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != before {
		t.Fatalf("saved as written, the file reads\n%s", got)
	}
	// One changed is that one alone, and one refused leaves every one as it was
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: true},
		Saved{Key: "secrets.keeper.token_env", Value: "OTHER_TOKEN"}); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(before, "token_env: ${KEEPER_TOKEN_NAME}", "token_env: OTHER_TOKEN", 1)
	if got := file(t, path); got != want {
		t.Fatalf("saved with one change, the file reads\n%s\nrather than\n%s", got, want)
	}
	if err := Save(cfg, Saved{Key: "secrets.keeper.enabled", Value: false},
		Saved{Key: "secrets.keeper.token_env", Value: "not a name"}); err == nil {
		t.Fatal("a variable no credential can be named by was saved")
	}
	if got := file(t, path); got != want {
		t.Fatalf("a refused save changed the file:\n%s", got)
	}
	// The order as written is no change
	if err := h.Reorder(cfg, []string{"keeper"}); err != nil {
		t.Fatal(err)
	}
	if got := file(t, path); got != want {
		t.Fatalf("ordered as written, the file reads\n%s", got)
	}
}

// The variable a store's credential is read from, as the profile names it, is one no command gets
func TestTheCredentialOfAStoreIsKeptFromCommands(t *testing.T) {
	t.Setenv("KEEPER_TOKEN_NAME", "REAL_TOKEN")
	h, cfg, _ := stores(t, keeping)
	if got := h.CredentialEnv(cfg); !reflect.DeepEqual(got, []string{"REAL_TOKEN"}) {
		t.Fatalf("the stores' credentials are read from %q, want REAL_TOKEN", got)
	}
	h, cfg, _ = stores(t, "")
	if got := h.CredentialEnv(cfg); !reflect.DeepEqual(got, []string{"KEEPER_TOKEN"}) {
		t.Fatalf("the stores' credentials are read from %q, want the store's own KEEPER_TOKEN", got)
	}
}
