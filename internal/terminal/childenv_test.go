package terminal

import (
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/config/credential"
	"github.com/nickheyer/icebath/v2/internal/hooks"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
)

// A registrant of the test's own: a place to run commands with a credential of its own, declared in lower case, and values it hands the
// profile's commands, two of them under names that are managed
type owning struct{}

func (owning) Backends() []Backend {
	return []Backend{{Name: "owned", Title: "Owned", Secrets: []string{"sample_backend_token"}}}
}

func (owning) Supplies(*config.Config) map[string]string {
	return map[string]string{"SAMPLE_SUPPLIED": "supplied", "SAMPLE_KEY_FILE": "supplied", "GH_TOKEN": "supplied"}
}

// A registrant that keeps a variable of its own from every command, as one that knows the file a service account's key is in does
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
	// The registrant that withholds sits in a registry nested in the terminal's, as a plugin's facet does
	nested := &Registry{}
	nested.Register(withholding{})
	tm.Register(nested)
	base.Register(config.Sections{{Key: "sampled", Title: "Sampled", Settings: []config.Setting{
		{Key: "sampled.key", Title: "Key", Default: "", Secret: true, Env: []string{"SAMPLE_SECRET_KEY"}},
		{Key: "sampled.address", Title: "Address", Default: "", Private: true, Env: []string{"SAMPLE_PRIVATE_URL"}},
		{Key: "sampled.open", Title: "Open", Default: "", Env: []string{"SAMPLE_OPEN_URL"}},
	}}})
	// The providers and speech services of the profile named default read these, one of them declared in lower case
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
		"an internal credential pattern":              {"AUXILIARY_SAMPLE_API_KEY", "GATEWAY_RELAY_SAMPLE_TOKEN", credential.Variable("sampled.token")},
		"the function handed to Managing":             {"SAMPLE_PROVIDER_URL", "SAMPLE_PROVIDER_TOKEN"},
		"a backend's credentials":                     {"SAMPLE_BACKEND_TOKEN"},
		"a setting that is Secret or Private":         {"SAMPLE_SECRET_KEY", "SAMPLE_PRIVATE_URL"},
		"a registrant that withholds it":              {"SAMPLE_KEY_FILE"},
		"the variables core packages read themselves": blocked,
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
	// The passthrough list is the one of the profile's settings alone
	_, passthrough, _ := base.Setting(terminalconfig.EnvPassthrough)
	for _, variable := range passthrough.Env {
		t.Setenv(variable, "")
	}
	// The profile's passthrough list names every managed variable, one in lower case, a name no rule covers and a key nothing declares
	listing := base.With(&config.Layer{Values: map[string]any{
		terminalconfig.EnvPassthrough: append(slices.Clone(managed), "gh_token", "SAMPLE_LISTED", "SAMPLE_OPEN_API_KEY")}})
	absent := func(where string, got map[string]string) {
		t.Helper()
		for rule, names := range rules {
			for _, name := range names {
				if value, ok := got[name]; ok {
					t.Errorf("%s has %s=%q, which %s keeps from every command", where, name, value, rule)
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

	// Without the list a command gets what no rule covers, and not the key that nothing declares
	bare := tm.ChildEnv(base, nil)
	absent("a command's environment", bare)
	holds("a command's environment", bare, plain)
	holds("a command's environment", bare, map[string]string{"SAMPLE_SUPPLIED": "supplied"})
	if value, ok := bare["SAMPLE_OPEN_API_KEY"]; ok {
		t.Errorf("a command got SAMPLE_OPEN_API_KEY=%q, which no passthrough list names", value)
	}
	if slices.Contains(asked, "") || !slices.Contains(asked, "default") {
		t.Errorf("the function handed to Managing was asked for the profiles %q, want default", asked)
	}

	// The list gives a command the names no rule covers, the key that nothing declares among them, and none of the managed ones
	passed := tm.Passthrough(listing)
	for _, name := range append(slices.Clone(managed), "gh_token") {
		if passed[name] {
			t.Errorf("the passthrough list gives %s", name)
		}
	}
	if !passed["SAMPLE_LISTED"] || !passed["SAMPLE_OPEN_API_KEY"] {
		t.Errorf("the passthrough list gives %v, want SAMPLE_LISTED and SAMPLE_OPEN_API_KEY", slices.Sorted(maps.Keys(passed)))
	}
	listed := tm.ChildEnv(listing, map[string]string{"SAMPLE_SECRET_KEY": "extra", "SAMPLE_EXTRA": "extra"})
	absent("a command's environment with the list", listed)
	holds("a command's environment with the list", listed, plain)
	holds("a command's environment with the list", listed, map[string]string{"SAMPLE_OPEN_API_KEY": "open key", "SAMPLE_SUPPLIED": "supplied",
		"SAMPLE_EXTRA": "extra"})

	// A remote place forwards the listed names and the values the registrants supply, the managed ones of both left out
	forwarded := tm.Forwarded(listing)
	absent("what a sandbox is forwarded", forwarded)
	holds("what a sandbox is forwarded", forwarded, map[string]string{"SAMPLE_LISTED": "listed", "SAMPLE_OPEN_API_KEY": "open key",
		"SAMPLE_SUPPLIED": "supplied"})
	if value, ok := tm.Forwarded(base)["SAMPLE_LISTED"]; ok {
		t.Errorf("a sandbox is forwarded SAMPLE_LISTED=%q, which no passthrough list names", value)
	}
	absent("a sandbox requested managed names", tm.Forwarded(listing, managed...))

	// A skill that asks for a managed variable does not get it, and gets a key that nothing declares
	asking := map[string]string{"SAMPLE_SKILL_API_KEY": "skill key"}
	for _, name := range managed {
		asking[name] = "asked"
	}
	values := tm.skillValues(listing, asking)
	absent("what a skill is given", values)
	holds("what a skill is given", values, map[string]string{"SAMPLE_SKILL_API_KEY": "skill key"})

	// A backend that sets a managed variable on purpose still sets it, but never one of an internal credential pattern, a key moved into
	// the keys file among them
	moved := credential.Variable("sampled.token")
	forced := tm.ChildEnv(listing, map[string]string{forcePrefix + "GH_TOKEN": "forced", forcePrefix + "AUXILIARY_SAMPLE_API_KEY": "forced",
		forcePrefix + moved: "forced"})
	if forced["GH_TOKEN"] != "forced" {
		t.Errorf("a backend that sets GH_TOKEN on purpose set %q", forced["GH_TOKEN"])
	}
	for _, name := range []string{"AUXILIARY_SAMPLE_API_KEY", moved} {
		if value, ok := forced[name]; ok {
			t.Errorf("a backend set %s=%q", name, value)
		}
	}
}
