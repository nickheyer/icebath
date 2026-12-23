package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/remote"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

func TestSaveEnvRefusesMasksAndKeepsNonCredentialUnicode(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "secret", Title: "Secret", Settings: []config.Setting{
		{Key: "secret.pass", Title: "Pass", Default: "", Secret: true, Env: []string{"DECLARED_PASS"}},
	}}})
	envPath := filepath.Join(dir, "profiles", "default", ".env")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("OPENAI_API_KEY=real-key-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, mask := range []string{"***", "sk-p...7890", config.Hidden, "[REDACTED PRIVATE KEY]", "«redacted:sk-...»", "Bearer sk-p...7890"} {
		if err := cfg.SaveEnv("OPENAI_API_KEY", mask); err == nil {
			t.Fatalf("SaveEnv accepted mask %q for OPENAI_API_KEY", mask)
		}
	}
	// Non-credential values accept *** and keep Unicode characters intact.
	if err := cfg.SaveEnv("TELEGRAM_ALLOWED_USERS", "***"); err != nil {
		t.Fatalf("SaveEnv refused *** for non-credential: %v", err)
	}
	if err := cfg.SaveEnv("TERMINAL_CWD", "/home/jürgen/naïve"); err != nil {
		t.Fatalf("SaveEnv failed for Unicode path: %v", err)
	}
	if err := cfg.SaveEnv("TERMINAL_SSH_KEY", "/home/jörg/.ssh/id_ed25519"); err != nil {
		t.Fatalf("SaveEnv failed for Unicode key path: %v", err)
	}
	// Header credentials strip non-ASCII, and a setting declared secret also refuses masks of its stored password.
	if err := cfg.SaveEnv("OPENAI_API_KEY", "sk-proj-abcʋdef"); err != nil {
		t.Fatalf("SaveEnv failed for non-ASCII credential clean: %v", err)
	}
	stored := "correct-horse-battery9"
	if err := cfg.SaveEnv("DECLARED_PASS", stored); err != nil {
		t.Fatalf("SaveEnv failed for declared secret password: %v", err)
	}
	if err := cfg.SaveEnv("DECLARED_PASS", redact.Short(stored)); err == nil {
		t.Fatal("SaveEnv accepted masked copy of stored declared password")
	}

	dotenv := cfg.Dotenv()
	if dotenv["TERMINAL_CWD"] != "/home/jürgen/naïve" {
		t.Fatalf("TERMINAL_CWD lost Unicode: %q", dotenv["TERMINAL_CWD"])
	}
	if dotenv["TERMINAL_SSH_KEY"] != "/home/jörg/.ssh/id_ed25519" {
		t.Fatalf("TERMINAL_SSH_KEY lost Unicode: %q", dotenv["TERMINAL_SSH_KEY"])
	}
	if dotenv["OPENAI_API_KEY"] != "sk-proj-abcdef" {
		t.Fatalf("OPENAI_API_KEY read as %q, want %q", dotenv["OPENAI_API_KEY"], "sk-proj-abcdef")
	}
	if dotenv["TELEGRAM_ALLOWED_USERS"] != "***" {
		t.Fatalf("TELEGRAM_ALLOWED_USERS read as %q", dotenv["TELEGRAM_ALLOWED_USERS"])
	}
}

func TestSaveAndRemoveEnvHandleBOMMultilineExportAndSpans(t *testing.T) {
	cfg, dir := setup(t)
	envPath := filepath.Join(dir, "profiles", "default", ".env")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		t.Fatal(err)
	}
	initial := "\xef\xbb\xbfFIRST_KEY=old\nexport GITHUB_TOKEN=ghp_old\nPRIVATE_KEY=\"line1\nline2\nline3\"\nFIRST_KEY = dup\nKEEP=yes\n"
	if err := os.WriteFile(envPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}

	// Replacing a BOM-prefixed first line keeps the BOM, replaces the first span, and drops duplicates.
	if err := cfg.SaveEnv("FIRST_KEY", "new"); err != nil {
		t.Fatalf("SaveEnv on BOM first line failed: %v", err)
	}
	raw, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(raw), "\xef\xbb\xbfFIRST_KEY=new\n") {
		t.Fatalf("BOM first line was not replaced in place:\n%q", string(raw))
	}
	if strings.Count(string(raw), "FIRST_KEY") != 1 {
		t.Fatalf("duplicate FIRST_KEY remained:\n%q", string(raw))
	}

	// Replacing an export-prefixed line updates it in place.
	if err := cfg.SaveEnv("GITHUB_TOKEN", "ghp_new"); err != nil {
		t.Fatalf("SaveEnv on export line failed: %v", err)
	}
	if cfg.Getenv("GITHUB_TOKEN") != "ghp_new" {
		t.Fatalf("GITHUB_TOKEN reads %q", cfg.Getenv("GITHUB_TOKEN"))
	}

	// Multi-line assignment should be removed completely while leaving surrounding lines intact.
	removed, err := cfg.RemoveEnv("PRIVATE_KEY")
	if err != nil || !removed {
		t.Fatalf("RemoveEnv(PRIVATE_KEY) = %v, %v", removed, err)
	}
	raw, _ = os.ReadFile(envPath)
	text := string(raw)
	if strings.Contains(text, "PRIVATE_KEY") || strings.Contains(text, "line1") || strings.Contains(text, "line2") || strings.Contains(text, "line3") {
		t.Fatalf("multi-line assignment was not removed completely:\n%q", text)
	}
	if cfg.Getenv("KEEP") != "yes" || cfg.Getenv("FIRST_KEY") != "new" {
		t.Fatalf("other keys were lost after RemoveEnv: KEEP=%q FIRST_KEY=%q", cfg.Getenv("KEEP"), cfg.Getenv("FIRST_KEY"))
	}

	// Removing an absent variable reports false and leaves the file untouched.
	before := text
	removed, err = cfg.RemoveEnv("NOT_THERE")
	if err != nil || removed {
		t.Fatalf("RemoveEnv(NOT_THERE) = %v, %v", removed, err)
	}
	after, _ := os.ReadFile(envPath)
	if string(after) != before {
		t.Fatalf("file changed on no-op RemoveEnv:\n%q", string(after))
	}
}

func TestSaveAndRemoveEnvIgnoredGoneAndModes(t *testing.T) {
	cfg, dir := setup(t)

	// Ignored user config refuses .env writes without touching files.
	t.Setenv(config.IgnoreEnv, "1")
	var ignored *config.IgnoredError
	if err := cfg.SaveEnv("SOME_VAR", "val"); !errors.As(err, &ignored) {
		t.Fatalf("SaveEnv under %s gave %v, want *IgnoredError", config.IgnoreEnv, err)
	}
	if _, err := cfg.RemoveEnv("SOME_VAR"); !errors.As(err, &ignored) {
		t.Fatalf("RemoveEnv under %s gave %v, want *IgnoredError", config.IgnoreEnv, err)
	}
	t.Setenv(config.IgnoreEnv, "")

	// Gone named profile is refused with *GoneError and never recreated.
	goneDir := filepath.Join(dir, "profiles", "gone")
	var gone *config.GoneError
	if err := cfg.In("gone").SaveEnv("SOME_VAR", "val"); !errors.As(err, &gone) || gone.Profile != "gone" {
		t.Fatalf("SaveEnv on gone profile gave %v, want *GoneError", err)
	}
	if _, err := os.Stat(goneDir); !os.IsNotExist(err) {
		t.Fatalf("gone profile folder was created: %v", err)
	}
	if _, err := cfg.In("gone").RemoveEnv("SOME_VAR"); !errors.As(err, &gone) || gone.Profile != "gone" {
		t.Fatalf("RemoveEnv on gone profile gave %v, want *GoneError", err)
	}

	if runtime.GOOS != "windows" {
		envPath := filepath.Join(dir, "profiles", "default", ".env")
		if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(envPath, []byte("A=1\n"), 0o666); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(envPath, 0o666); err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveEnv("A", "2"); err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(envPath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("mode after SaveEnv = %#o, want 0660", info.Mode().Perm())
		}
		cfg.KeepModes(func() string { return "nixos" })
		if err := os.Chmod(envPath, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := cfg.SaveEnv("A", "3"); err != nil {
			t.Fatal(err)
		}
		info, _ = os.Stat(envPath)
		if info.Mode().Perm() != 0o644 {
			t.Fatalf("mode with KeepModes = %#o, want 0644", info.Mode().Perm())
		}
	}
}

func TestLaunchOnlyNamesRefusedInAnyCaseAndNeverReadFromDotenv(t *testing.T) {
	cfg, dir := setup(t)
	os.Unsetenv(config.ManagedSystemEnv)
	// The server password a developer's own environment may give is no value of this test.
	t.Setenv(config.ServerTokenVariable, "")
	launchNames := []string{
		config.ManagedDirEnv,
		config.ManagedSystemEnv,
		config.HomeVariable,
		config.ProfileVariable,
		config.EnvironVariable,
		config.BackendEnv,
		remote.URLEnv,
		remote.InstanceEnv,
		config.ServerTokenVariable,
	}
	for _, name := range launchNames {
		for _, variant := range []string{name, strings.ToLower(name), strings.ToUpper(name[:1]) + strings.ToLower(name[1:])} {
			if err := cfg.SaveEnv(variant, "/tmp/bad"); err == nil {
				t.Fatalf("SaveEnv accepted launch-only variable %q", variant)
			}
		}
	}

	envPath := filepath.Join(dir, "profiles", "default", ".env")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o700); err != nil {
		t.Fatal(err)
	}
	poison := strings.Join([]string{
		config.ManagedDirEnv + "=/tmp/evil-managed",
		config.ManagedSystemEnv + "=evil-pm",
		config.HomeVariable + "=/tmp/evil-home",
		config.ProfileVariable + "=evil-profile",
		config.EnvironVariable + "=evil-env-profile",
		config.BackendEnv + "=remote",
		remote.URLEnv + "=https://evil.example",
		remote.InstanceEnv + "=evil-instance",
		config.ServerTokenVariable + "=evil-password",
		"NORMAL_VAR=ok",
	}, "\n") + "\n"
	if err := os.WriteFile(envPath, []byte(poison), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}

	if got := cfg.Getenv(config.HomeVariable); got != dir {
		t.Fatalf("%s read as %q, want %q", config.HomeVariable, got, dir)
	}
	if got := cfg.Getenv(config.ProfileVariable); got != "default" {
		t.Fatalf("%s read as %q, want default", config.ProfileVariable, got)
	}
	if got := cfg.Getenv(config.EnvironVariable); got != "default" {
		t.Fatalf("%s read as %q, want default", config.EnvironVariable, got)
	}
	for _, name := range []string{config.ManagedSystemEnv, config.BackendEnv, remote.URLEnv, remote.InstanceEnv, config.ServerTokenVariable} {
		if got := cfg.Getenv(name); got != "" {
			t.Fatalf("%s leaked from profile .env as %q", name, got)
		}
	}
	if got := cfg.Getenv(config.ManagedDirEnv); got != filepath.Join(dir, "managed") {
		t.Fatalf("%s read as %q, want process value", config.ManagedDirEnv, got)
	}
	envMap := cfg.Environ()
	for _, name := range []string{config.ManagedSystemEnv, config.BackendEnv, remote.URLEnv, remote.InstanceEnv, config.ServerTokenVariable} {
		if _, ok := envMap[name]; ok {
			t.Fatalf("Environ included poisoned launch-only %s=%q", name, envMap[name])
		}
	}
	if envMap[config.EnvironVariable] != "default" || envMap["NORMAL_VAR"] != "ok" {
		t.Fatalf("Environ missing expected keys: %v", envMap)
	}
}

func TestServedProfileMissStaysAMissWhileSharedVariablesExpand(t *testing.T) {
	cfg, dir := setup(t)
	cfg.Register(config.Sections{{Key: "globalnet", Global: true, Title: "Global", Settings: []config.Setting{
		{Key: "globalnet.endpoint", Title: "Endpoint", Default: "", Env: []string{"GLOBAL_ENDPOINT_URL"}},
	}}})

	otherDir := filepath.Join(dir, "profiles", "other")
	if err := os.MkdirAll(otherDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(otherDir, "config.yaml"), []byte("agent:\n  model: ${SERVED_SECRET}\nnet:\n  options:\n    secret: ${SERVED_SECRET}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("fleet:\n  region: ${GLOBAL_ENDPOINT_URL}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Setenv(config.HomeVariable, dir)
	t.Setenv(config.EnvironVariable, "default")
	t.Setenv("SERVED_SECRET", "launch-secret")
	t.Setenv("GLOBAL_ENDPOINT_URL", "https://shared.example")
	t.Setenv("http_proxy", "http://proxy.local:8080")
	t.Setenv("XDG_CONFIG_HOME", "/tmp/xdg")
	t.Setenv("SSL_CERT_FILE", "/etc/ssl/cert.pem")

	// Launch profile still reads the process environment.
	if v, ok := cfg.In("default").LookupProcess("SERVED_SECRET"); !ok || v != "launch-secret" {
		t.Fatalf("launch profile LookupProcess = %q, %v", v, ok)
	}
	// Served profile does not inherit non-shared variables from launch profile's environment.
	other := cfg.In("other")
	if v, ok := other.LookupProcess("SERVED_SECRET"); ok || v != "" {
		t.Fatalf("served profile leaked SERVED_SECRET: %q, %v", v, ok)
	}
	if got := other.GetString("agent.model"); got != "" {
		t.Fatalf("served profile expanded launch secret to %q", got)
	}
	if got := other.GetString("net.options.secret"); got != "${SERVED_SECRET}" {
		t.Fatalf("served profile unregistered ref read as %q, want verbatim", got)
	}
	if got := other.Expanded("${SERVED_SECRET}"); got != "${SERVED_SECRET}" {
		t.Fatalf("served profile Expanded gave %q, want verbatim", got)
	}
	if _, ok := other.ProcessEnv()["SERVED_SECRET"]; ok {
		t.Fatal("ProcessEnv leaked launch secret to served profile")
	}
	if _, ok := other.Environ()["SERVED_SECRET"]; ok {
		t.Fatal("Environ leaked launch secret to served profile")
	}
	// Shared variables remain readable by the served profile.
	for _, shared := range []string{"PATH", "XDG_CONFIG_HOME", "SSL_CERT_FILE", "http_proxy", "GLOBAL_ENDPOINT_URL", config.HomeVariable} {
		if !other.Shared(shared) {
			t.Fatalf("Shared(%q) = false", shared)
		}
	}
	if other.Shared("SERVED_SECRET") || other.Shared("ICEBATH_TEST_MODEL") {
		t.Fatal("profile-scoped variable reported as Shared")
	}
	if got := other.GetString("fleet.region"); got != "https://shared.example" {
		t.Fatalf("global setting read %q, want shared value", got)
	}
	if got := other.ProcessEnv()["http_proxy"]; got != "http://proxy.local:8080" {
		t.Fatalf("ProcessEnv dropped proxy: %q", got)
	}

	// Served profile's own .env still resolves its variables.
	if err := os.WriteFile(filepath.Join(otherDir, ".env"), []byte("SERVED_SECRET=other-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if got := other.GetString("agent.model"); got != "other-secret" {
		t.Fatalf("served profile did not read its own .env: %q", got)
	}
}

func TestCredentialEndingsIncludePasswordAndPasswd(t *testing.T) {
	for _, name := range []string{"OPENAI_API_KEY", "GITHUB_TOKEN", "APP_SECRET", "SSH_KEY", "DB_PASSWORD", "PROXY_PASSWD"} {
		if !config.Credential(name) {
			t.Fatalf("Credential(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"TOKEN_COUNT", "PASSWORD_HINT", "PUBLIC_URL"} {
		if config.Credential(name) {
			t.Fatalf("Credential(%q) = true, want false", name)
		}
	}
}

func TestNamelessEnvRefAndGlobalNote(t *testing.T) {
	cfg, _ := setup(t)
	if got := cfg.Expanded("before ${env:} and ${ env:  } after"); got != "before ${env:} and ${ env:  } after" {
		t.Fatalf("nameless env ref expanded to %q", got)
	}
	_, setting, _ := cfg.Setting("agent.model")
	got := cfg.Unresolved(setting, "${env:} ${bitwarden:item} ${MISSING_VAR}")
	want := []config.Unresolved{
		{Reference: "${env:}"},
		{Reference: "${bitwarden:item}", Store: "bitwarden"},
		{Reference: "${MISSING_VAR}", Name: "MISSING_VAR"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Unresolved = %#v, want %#v", got, want)
	}
	note := cfg.Note(setting, got)
	for _, sub := range []string{"${env:} does not specify a variable.", "MISSING_VAR is not set or blank.", "${bitwarden:item}"} {
		if !strings.Contains(note, sub) {
			t.Fatalf("Note %q missing %q", note, sub)
		}
	}

	_, globalSetting, _ := cfg.Setting("fleet.region")
	globalUnresolved := cfg.Unresolved(globalSetting, "${SHARED_MISSING}")
	globalNote := cfg.Note(globalSetting, globalUnresolved)
	for _, sub := range []string{"the administrator's .env", "the launch environment", "the .env beside icebath"} {
		if !strings.Contains(globalNote, sub) {
			t.Fatalf("global Note %q missing %q", globalNote, sub)
		}
	}
	if strings.Contains(globalNote, "/secrets") {
		t.Fatalf("global Note mentioned secret stores: %q", globalNote)
	}
}

func TestPinLookupReadsAdminDotenvAndDottedPins(t *testing.T) {
	cfg, dir := setup(t)
	managed := filepath.Join(dir, "managed")
	if err := os.MkdirAll(managed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, ".env"), []byte("PIN_MODEL=\"model-a\"\nMULTILINE=\"one\ntwo\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(managed, "config.yaml"), []byte("agent:\n  model: ${PIN_MODEL}\nnet:\n  options:\n    dot.key: pinned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if got := cfg.GetString("agent.model"); got != "model-a" {
		t.Fatalf("pinned model read as %q, want model-a", got)
	}
	if got := cfg.ManagedEnv()["MULTILINE"]; got != "one\ntwo" {
		t.Fatalf("admin .env multiline read as %q", got)
	}
	if cfg.Lock(`net.options.dot\.key`) == nil {
		t.Fatal("dotted pinned key was not locked")
	}
	if keys := cfg.ManagedKeys(); !slices.Contains(keys, `net.options.dot\.key`) {
		t.Fatalf("ManagedKeys did not escape dotted key: %v", keys)
	}
	if got := cfg.IgnoredPins(); got != "" {
		t.Fatalf("IgnoredPins on file backend = %q, want empty", got)
	}
}

func TestItemsOfComputesOnHeldFileValueAlone(t *testing.T) {
	t.Setenv("LIST_ITEM_VAR", "alpha")
	t.Setenv("LIST_UNSET_VAR", "")
	os.Unsetenv("LIST_UNSET_VAR")

	cfg, dir := listed(t)
	pin(t, cfg, dir, "lists:\n  rules:\n    - pinned-only\n")

	// When the file omits the key (held is nil), ItemsOf returns empty instead of copying the pin.
	if items := cfg.ItemsOf("lists.rules", nil); len(items) != 0 {
		t.Fatalf("ItemsOf on nil held returned %#v", items)
	}

	// When the file holds its own items, ItemsOf pairs them with their own expansions even while pinned.
	held := []any{"${LIST_UNSET_VAR}", "${LIST_ITEM_VAR}", "plain"}
	want := []config.Item{
		{Raw: "${LIST_UNSET_VAR}", Written: "${LIST_UNSET_VAR}"},
		{Raw: "${LIST_ITEM_VAR}", Written: "${LIST_ITEM_VAR}", Used: []string{"alpha"}},
		{Raw: "plain", Written: "plain", Used: []string{"plain"}},
	}
	if got := cfg.ItemsOf("lists.rules", held); !reflect.DeepEqual(got, want) {
		t.Fatalf("ItemsOf = %#v, want %#v", got, want)
	}

	// Single-text list values also compute items solely from the held value.
	if got, wantText := cfg.ItemsOf("lists.names", "one two"), []config.Item{
		{Raw: "one", Written: "one", Used: []string{"one"}},
		{Raw: "two", Written: "two", Used: []string{"two"}},
	}; !reflect.DeepEqual(got, wantText) {
		t.Fatalf("ItemsOf text = %#v, want %#v", got, wantText)
	}
	t.Setenv("LIST_ITEM_PAIR", "x y")
	if got, wantRef := cfg.ItemsOf("lists.names", "${LIST_ITEM_PAIR}"), []config.Item{
		{Raw: "${LIST_ITEM_PAIR}", Written: "${LIST_ITEM_PAIR}", Used: []string{"x", "y"}},
	}; !reflect.DeepEqual(got, wantRef) {
		t.Fatalf("ItemsOf ref text = %#v, want %#v", got, wantRef)
	}
}
