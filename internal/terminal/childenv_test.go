package terminal

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/config/credential"
	"github.com/lotekrelay/icebath/v2/internal/hooks"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
)

// owning is a test registrant with a lowercase backend secret and supplied values, including managed names.
type owning struct{}

func (owning) Backends() []Backend {
	return []Backend{{Name: "owned", Title: "Owned", Secrets: []string{"sample_backend_token"}}}
}

func (owning) Supplies(*config.Config) map[string]string {
	return map[string]string{"SAMPLE_SUPPLIED": "supplied", "SAMPLE_KEY_FILE": "supplied", "GH_TOKEN": "supplied"}
}

// withholding is a test registrant that withholds a service account key file variable.
type withholding struct{}

func (withholding) Backends() []Backend { return nil }

func (withholding) Withholds(*config.Config) []string { return []string{"SAMPLE_KEY_FILE"} }

func TestWhatNoCommandGetsIsWhatItsOwnerDeclares(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	base := config.New(dir)
	tm := New(base, hooks.New(base))
	tm.Register(owning{})
	// Nested registries should contribute withheld variables just like plugin facets.
	nested := &Registry{}
	nested.Register(withholding{})
	tm.Register(nested)
	base.Register(config.Sections{{Key: "sampled", Title: "Sampled", Settings: []config.Setting{
		{Key: "sampled.key", Title: "Key", Default: "", Secret: true, Env: []string{"SAMPLE_SECRET_KEY"}},
		{Key: "sampled.address", Title: "Address", Default: "", Private: true, Env: []string{"SAMPLE_PRIVATE_URL"}},
		{Key: "sampled.open", Title: "Open", Default: "", Env: []string{"SAMPLE_OPEN_URL"}},
	}}})
	// Provider and speech service variables for the default profile, including a lowercase declaration.
	var asked []string
	tm.Managing(func(cfg *config.Config) []string {
		asked = append(asked, cfg.Profile())
		return map[string][]string{"default": {"sample_provider_url", "SAMPLE_PROVIDER_TOKEN"}}[cfg.Profile()]
	})
	if err := base.Load(); err != nil {
		t.Fatal(err)
	}
	if err := base.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tm.Close()
		base.Close()
	})
	rules := map[string][]string{
		"internal credential pattern":         {"AUXILIARY_SAMPLE_API_KEY", "GATEWAY_RELAY_SAMPLE_TOKEN", credential.Variable("sampled.token")},
		"Managing callback":                   {"SAMPLE_PROVIDER_URL", "SAMPLE_PROVIDER_TOKEN"},
		"backend secrets":                     {"SAMPLE_BACKEND_TOKEN"},
		"Secret or Private setting":           {"SAMPLE_SECRET_KEY", "SAMPLE_PRIVATE_URL"},
		"withholding registrant":              {"SAMPLE_KEY_FILE"},
		"core package blocked variables list": blocked,
	}
	var managed []string
	for _, names := range rules {
		managed = append(managed, names...)
	}
	for _, name := range managed {
		t.Setenv(name, "value of "+name)
	}
	plain := map[string]string{"SAMPLE_PLAIN": "plain", "SAMPLE_LISTED": "listed", "SAMPLE_OPEN_URL": "open address"}
	for name, value := range plain {
		t.Setenv(name, value)
	}
	t.Setenv("SAMPLE_OPEN_API_KEY", "open key")
	// Clear env vars backing the passthrough setting so only layer values apply.
	_, passthrough, _ := base.Setting(terminalconfig.EnvPassthrough)
	for _, variable := range passthrough.Env {
		t.Setenv(variable, "")
	}
	// Add every managed variable (including lowercase), an unlisted plain var, and an undeclared key.
	listing := base.With(&config.Layer{Values: map[string]any{
		terminalconfig.EnvPassthrough: append(slices.Clone(managed), "gh_token", "SAMPLE_LISTED", "SAMPLE_OPEN_API_KEY")}})
	absent := func(where string, got map[string]string) {
		t.Helper()
		for rule, names := range rules {
			for _, name := range names {
				if value, ok := got[name]; ok {
					t.Errorf("%s contains %s=%q, expected withheld by %s", where, name, value, rule)
				}
			}
		}
	}
	holds := func(where string, got, want map[string]string) {
		t.Helper()
		for name, value := range want {
			if got[name] != value {
				t.Errorf("%s has %s=%q, want %q", where, name, got[name], value)
			}
		}
	}

	// Without passthrough, commands receive plain vars but not managed vars or undeclared API keys.
	bare := tm.ChildEnv(base, nil)
	absent("command env", bare)
	holds("command env", bare, plain)
	holds("command env", bare, map[string]string{"SAMPLE_SUPPLIED": "supplied"})
	if value, ok := bare["SAMPLE_OPEN_API_KEY"]; ok {
		t.Errorf("command env contains SAMPLE_OPEN_API_KEY=%q without passthrough", value)
	}
	if slices.Contains(asked, "") || !slices.Contains(asked, "default") {
		t.Errorf("Managing callback queried profiles %q, want default", asked)
	}

	// Passthrough allows unlisted plain vars and undeclared API keys, while still blocking managed secrets.
	passed := tm.Passthrough(listing)
	for _, name := range append(slices.Clone(managed), "gh_token") {
		if passed[name] {
			t.Errorf("passthrough unexpectedly allowed managed variable %s", name)
		}
	}
	if !passed["SAMPLE_LISTED"] || !passed["SAMPLE_OPEN_API_KEY"] {
		t.Errorf("passthrough allowed %v, want SAMPLE_LISTED and SAMPLE_OPEN_API_KEY", slices.Sorted(maps.Keys(passed)))
	}
	listed := tm.ChildEnv(listing, map[string]string{"SAMPLE_SECRET_KEY": "extra", "SAMPLE_EXTRA": "extra"})
	absent("command env with passthrough", listed)
	holds("command env with passthrough", listed, plain)
	holds("command env with passthrough", listed, map[string]string{"SAMPLE_OPEN_API_KEY": "open key", "SAMPLE_SUPPLIED": "supplied",
		"SAMPLE_EXTRA": "extra"})

	// Remote sandboxes forward passthrough and supplied variables, excluding managed secrets.
	forwarded := tm.Forwarded(listing)
	absent("forwarded sandbox env", forwarded)
	holds("forwarded sandbox env", forwarded, map[string]string{"SAMPLE_LISTED": "listed", "SAMPLE_OPEN_API_KEY": "open key",
		"SAMPLE_SUPPLIED": "supplied"})
	if value, ok := tm.Forwarded(base)["SAMPLE_LISTED"]; ok {
		t.Errorf("sandbox forwarded SAMPLE_LISTED=%q without passthrough", value)
	}
	absent("sandbox env with requested managed names", tm.Forwarded(listing, managed...))

	// Skills receive undeclared keys but never managed variables.
	asking := map[string]string{"SAMPLE_SKILL_API_KEY": "skill key"}
	for _, name := range managed {
		asking[name] = "asked"
	}
	values := tm.skillValues(listing, asking)
	absent("skill values", values)
	holds("skill values", values, map[string]string{"SAMPLE_SKILL_API_KEY": "skill key"})

	// Backends can force non-internal managed variables, but never internal credential patterns or migrated keys.
	moved := credential.Variable("sampled.token")
	forced := tm.ChildEnv(listing, map[string]string{forcePrefix + "GH_TOKEN": "forced", forcePrefix + "AUXILIARY_SAMPLE_API_KEY": "forced",
		forcePrefix + moved: "forced"})
	if forced["GH_TOKEN"] != "forced" {
		t.Errorf("forced GH_TOKEN = %q, want %q", forced["GH_TOKEN"], "forced")
	}
	for _, name := range []string{"AUXILIARY_SAMPLE_API_KEY", moved} {
		if value, ok := forced[name]; ok {
			t.Errorf("forced internal secret %s=%q unexpectedly included", name, value)
		}
	}
}

// TestTheServerPasswordReachesNoChild verifies that the password ICEBATH_SERVER_TOKEN gives the server never reaches a child process:
// not a command for the agent or for the user, even when a passthrough lists the variable or a backend forces it, not a remote sandbox,
// and not a program the server runs for itself.
func TestTheServerPasswordReachesNoChild(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	const password = "chosen-password-0123456789"
	t.Setenv(serverconfig.TokenVariable, password)
	cfg := config.New(dir)
	host := New(cfg, nil)
	t.Cleanup(func() {
		host.Close()
		cfg.Close()
	})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	passing := cfg.With(&config.Layer{Values: map[string]any{terminalconfig.EnvPassthrough: []string{serverconfig.TokenVariable}}})
	sandboxed, _ := host.Forward(passing, nil, serverconfig.TokenVariable)
	for where, env := range map[string]map[string]string{
		"ChildEnv":                     host.ChildEnv(passing, nil),
		"PersonEnv":                    host.PersonEnv(passing, nil),
		"ChildEnv with a forced value": host.ChildEnv(cfg, map[string]string{forcePrefix + serverconfig.TokenVariable: password}),
		"Forwarded":                    host.Forwarded(passing, serverconfig.TokenVariable),
		"Forward":                      sandboxed,
	} {
		for name, value := range env {
			if strings.EqualFold(name, serverconfig.TokenVariable) || value == password {
				t.Errorf("%s has %s=%q", where, name, value)
			}
		}
	}
	if passed := host.Passthrough(passing); passed[serverconfig.TokenVariable] {
		t.Errorf("Passthrough() lets %s through", serverconfig.TokenVariable)
	}
	for _, entry := range ownEnviron() {
		if name, value, _ := strings.Cut(entry, "="); strings.EqualFold(name, serverconfig.TokenVariable) || value == password {
			t.Errorf("ownEnviron has %s", name)
		}
	}
}
