package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
)

// TestGhostDetailNeverExpandsAVariable checks that a keys file variable overriding a different value in the settings file is reported
// with the settings value as written, so a variable it references is never printed as what it holds.
func TestGhostDetailNeverExpandsAVariable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("DEMO_ADDRESS", "")
	t.Setenv("DEMO_TOKEN", "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "demo", Title: "Demo", Settings: []config.Setting{
		{Key: "demo.address", Title: "Address", Default: "", Env: []string{"DEMO_ADDRESS"}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("demo.address", "https://hooks.example/${DEMO_TOKEN}"); err != nil {
		t.Fatal(err)
	}
	profile := cfg.ProfileDir("default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, ".env"), []byte("DEMO_ADDRESS=https://other.example/\nDEMO_TOKEN=token-held-in-env\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	found, err := variables(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var ghost bool
	for _, finding := range found {
		if !strings.HasPrefix(finding.Key, "ghost:") {
			continue
		}
		ghost = true
		if said := finding.Text + finding.Detail + finding.Fix; strings.Contains(said, "token-held-in-env") {
			t.Errorf("ghost finding printed the variable it references: %+v", finding)
		}
		if !strings.Contains(finding.Detail, "${DEMO_TOKEN}") {
			t.Errorf("ghost finding does not say the settings value as written: %+v", finding)
		}
	}
	if !ghost {
		t.Fatalf("findings = %+v, want a ghost finding", found)
	}
}

// addressFixture loads a profile with an address setting and a list of addresses, both read from a variable, and a list of folders.
func addressFixture(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("DEMO_ADDRESS", "")
	t.Setenv("DEMO_MIRRORS", "")
	t.Setenv("DEMO_PORT", "")
	t.Setenv("DEMO_HOOK", "")
	t.Setenv("DEMO_HOOKS", "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "demo", Title: "Demo", Settings: []config.Setting{
		{Key: "demo.address", Title: "Address", Default: "", Env: []string{"DEMO_ADDRESS"}},
		{Key: "demo.hook", Title: "Hook", Default: "", Env: []string{"DEMO_HOOK"}, Starts: []string{"https://"}},
		{Key: "demo.hooks", Title: "Hooks", Default: []string{}, Env: []string{"DEMO_HOOKS"}, Starts: []string{"https://"}},
		{Key: "demo.mirrors", Title: "Mirrors", Default: []string{}, Env: []string{"DEMO_MIRRORS"}},
		{Key: "demo.folders", Title: "Folders", Default: []string{}, Path: &config.Path{Kind: config.PathFolder}},
		{Key: "demo.env", Title: "Variables", Default: map[string]any{},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Value", Default: ""}}}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestGhostDetailSaysAnAddressWithoutItsCredentials checks that a keys file variable overriding a different address, or list of
// addresses, in the settings file is reported with each address said as /settings says it, without its credentials or query, a port
// written as a variable reference included.
func TestGhostDetailSaysAnAddressWithoutItsCredentials(t *testing.T) {
	cfg := addressFixture(t)
	if err := cfg.Set("demo.address", "http://person:file-password@one.example:${DEMO_PORT}/hook?token=file-query"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("demo.mirrors", []any{"https://person:file-password@three.example", "plain"}); err != nil {
		t.Fatal(err)
	}
	profile := cfg.ProfileDir("default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, ".env"), []byte("DEMO_PORT=8080\nDEMO_ADDRESS=https://person:env-password@two.example/\n"+
		"DEMO_MIRRORS=https://person:env-password@four.example,https://five.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := variables(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string][]string{
		"ghost:DEMO_ADDRESS:demo.address": {"https://two.example", "http://one.example:${DEMO_PORT}/hook"},
		"ghost:DEMO_MIRRORS:demo.mirrors": {"https://four.example", "https://five.example", "https://three.example", "plain"},
	}
	for _, finding := range found {
		want, ok := wants[finding.Key]
		if !ok {
			continue
		}
		delete(wants, finding.Key)
		said := finding.Text + finding.Detail + finding.Fix
		for _, held := range []string{"file-password", "env-password", "file-query"} {
			if strings.Contains(said, held) {
				t.Errorf("ghost finding printed %q: %+v", held, finding)
			}
		}
		for _, address := range want {
			if !strings.Contains(finding.Detail, address) {
				t.Errorf("ghost finding does not say %q: %+v", address, finding)
			}
		}
	}
	if len(wants) > 0 {
		t.Fatalf("findings = %+v, missing ghost findings %v", found, wants)
	}
}

// TestGhostDetailSaysAValueOfAnAddressSettingAsAnAddress checks that a value of a setting that allows only addresses is said as an
// address, without its credentials and with its query but the value of a parameter that names a credential, also when it is too
// malformed to parse and looks like a pattern, as a "$" at its end and a "^" in its password make it.
func TestGhostDetailSaysAValueOfAnAddressSettingAsAnAddress(t *testing.T) {
	cfg := addressFixture(t)
	if err := cfg.Set("demo.hook", "https://person:pa^ss-file-password@exa%mple.com/a?v=1&token=file-password$"); err != nil {
		t.Fatal(err)
	}
	profile := cfg.ProfileDir("default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("demo.hooks", []any{"https://kept.example/c"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, ".env"), []byte("DEMO_HOOK=https://person:pa^ss-env-password@exa%mple.com/b?v=2&token=env-password$\n"+
		"DEMO_HOOKS=https://person:pa^ss-env-password@exa%mple.com/d?v=4&token=env-password$\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := variables(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string][]string{
		"ghost:DEMO_HOOK:demo.hook":   {"https://exa%mple.com/b?v=2&token=***", "https://exa%mple.com/a?v=1&token=***"},
		"ghost:DEMO_HOOKS:demo.hooks": {"https://exa%mple.com/d?v=4&token=***", "https://kept.example/c"},
	}
	for _, finding := range found {
		want, ok := wants[finding.Key]
		if !ok {
			continue
		}
		delete(wants, finding.Key)
		if strings.Contains(finding.Detail, "-password") {
			t.Errorf("ghost finding printed a password: %+v", finding)
		}
		for _, address := range want {
			if !strings.Contains(finding.Detail, address) {
				t.Errorf("ghost finding does not say %q: %+v", address, finding)
			}
		}
	}
	if len(wants) > 0 {
		t.Fatalf("findings = %+v, missing ghost findings %v", found, wants)
	}
}

// TestGhostDetailKeepsTheQueryThatTellsTheValuesApart checks that a keys file variable overriding an address in the settings file
// that differs from it only in its query is reported with both queries, the value of a parameter that names a credential masked, so
// the finding does not say the same address twice.
func TestGhostDetailKeepsTheQueryThatTellsTheValuesApart(t *testing.T) {
	cfg := addressFixture(t)
	if err := cfg.Set("demo.address", "https://svc.example/openai?api-version=2024-10-21&api-key=file-password"); err != nil {
		t.Fatal(err)
	}
	profile := cfg.ProfileDir("default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, ".env"),
		[]byte("DEMO_ADDRESS=https://svc.example/openai?api-version=2025-04-01&api-key=env-password\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	found, err := variables(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, finding := range found {
		if finding.Key != "ghost:DEMO_ADDRESS:demo.address" {
			continue
		}
		if strings.Contains(finding.Detail, "-password") {
			t.Errorf("ghost finding printed a key: %+v", finding)
		}
		for _, address := range []string{"https://svc.example/openai?api-version=2025-04-01&api-key=***",
			"https://svc.example/openai?api-version=2024-10-21&api-key=***"} {
			if !strings.Contains(finding.Detail, address) {
				t.Errorf("ghost finding does not say %q: %+v", address, finding)
			}
		}
		return
	}
	t.Fatalf("findings = %+v, want a ghost finding for demo.address", found)
}

// TestValueFindingsSayValuesAsSettingsDoes checks that a table written as a string is said by its count, and that the invalid items of
// a list are said without the credentials of an address, as /settings says them.
func TestValueFindingsSayValuesAsSettingsDoes(t *testing.T) {
	cfg := addressFixture(t)
	path := filepath.Join(cfg.ProfileDir("default"), "config.yaml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("demo:\n  env: '{GITHUB_TOKEN: quoted-table-token}'\n"+
		"  folders: ['/srv/kept', 'https://person:item-password@example.com/x', '^https://(www\\.)?pattern\\.example/.*$',\n"+
		"    'curl http://person:item-password@text.example/y', 'https://person:item-password@example.com/q?api-version=2&token=item-password']\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	found, err := keys(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string]string{"demo.env": "1 variable", "demo.folders": "https://example.com/x"}
	for _, finding := range found {
		said := finding.Text + finding.Detail + finding.Fix
		for _, held := range []string{"quoted-table-token", "item-password"} {
			if strings.Contains(said, held) {
				t.Errorf("finding printed %q: %+v", held, finding)
			}
		}
		// A pattern is said whole, its group and quantifier included; text with an address in it keeps all but the password.
		// An address keeps its query but the value of a parameter that names a credential.
		if strings.HasPrefix(finding.Detail, "demo.folders:") && (!strings.Contains(finding.Detail, `^https://(www\.)?pattern\.example/.*$`) ||
			!strings.Contains(finding.Detail, "curl http://***:***@text.example/y") ||
			!strings.Contains(finding.Detail, "https://example.com/q?api-version=2&token=***")) {
			t.Errorf("finding for demo.folders does not say each item as /settings does: %+v", finding)
		}
		for key, want := range wants {
			if strings.HasPrefix(finding.Detail, key+":") {
				if !strings.Contains(finding.Detail, want) {
					t.Errorf("finding for %s does not say %q: %+v", key, want, finding)
				}
				delete(wants, key)
			}
		}
	}
	if len(wants) > 0 {
		t.Fatalf("findings = %+v, missing findings for %v", found, wants)
	}
}

// TestGhostDetailSaysATableByItsCount checks that a keys file variable overriding a different table in the settings file is reported
// with each table said as a count, as /settings says a table, so no value of an entry is printed, secret-looking or not.
func TestGhostDetailSaysATableByItsCount(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	t.Setenv("DEMO_ENV", "")
	cfg := config.New(dir)
	cfg.Register(config.Sections{{Key: "demo", Title: "Demo", Settings: []config.Setting{
		{Key: "demo.env", Title: "Variables", Default: map[string]any{}, Env: []string{"DEMO_ENV"},
			Entry: &config.Entry{Noun: "variable", Fields: []config.Setting{{Title: "Value", Default: ""}}}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("demo.env", map[string]any{"GITHUB_TOKEN": "file-held-token"}); err != nil {
		t.Fatal(err)
	}
	profile := cfg.ProfileDir("default")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, ".env"), []byte(`DEMO_ENV={"GITHUB_TOKEN":"env-held-token","OTHER":"x"}`+"\n"),
		0o600); err != nil {
		t.Fatal(err)
	}
	found, err := variables(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	var ghost bool
	for _, finding := range found {
		if !strings.HasPrefix(finding.Key, "ghost:") {
			continue
		}
		ghost = true
		said := finding.Text + finding.Detail + finding.Fix
		for _, held := range []string{"file-held-token", "env-held-token"} {
			if strings.Contains(said, held) {
				t.Errorf("ghost finding printed %q: %+v", held, finding)
			}
		}
		if !strings.Contains(finding.Detail, "2 variables") || !strings.Contains(finding.Detail, "1 variable") {
			t.Errorf("ghost finding does not count the tables: %+v", finding)
		}
	}
	if !ghost {
		t.Fatalf("findings = %+v, want a ghost finding", found)
	}
}
