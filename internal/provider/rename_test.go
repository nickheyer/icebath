package provider_test

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	contextsconfig "github.com/nickheyer/icebath/v2/internal/contexts/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	modelsconfig "github.com/nickheyer/icebath/v2/internal/models/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
)

// A profile with providers of the test's kind and the settings that name them as other plugins' do: the limits by provider and the
// thresholds by model and provider, a setting that picks a provider and one that picks an account beside it; with the path of its
// config.yaml
func naming(t *testing.T) (*config.Config, *provider.Provider, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(specs{})
	modelsconfig.Register(cfg, func(values *config.Config) []config.Option { return p.Options(values)() }, providerconfig.PickProvider)
	contextsconfig.Register(cfg, func(*config.Config) []config.Option { return nil })
	cfg.Register(config.Sections{{Key: "picks", Title: "Picks", Settings: []config.Setting{
		{Key: "picks.provider", Title: "Provider", Default: "", Picks: providerconfig.PickProvider},
		{Key: "picks.account", Title: "Account", Default: "", Picks: providerconfig.PickAccount},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	return cfg, p, filepath.Join(cfg.ProfileDir("default"), "config.yaml")
}

// Writes the file by hand, then has icebath write it once with what it holds, so the text a change is compared with is as icebath writes
// what it does not change
func filed(t *testing.T, cfg *config.Config, path, text string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text+"other:\n  kept: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set("other.kept", 1); err != nil {
		t.Fatal(err)
	}
	return reread(t, path)
}

func reread(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The text with each old part put in its new one, each of which the text holds once
func replaced(t *testing.T, text string, pairs ...string) string {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		if n := strings.Count(text, pairs[i]); n != 1 {
			t.Fatalf("the file holds %q %d times:\n%s", pairs[i], n, text)
		}
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	return text
}

// A profile's file whose providers, accounts and the entries that name them have comments and references around and inside them
const named = `# The providers of this profile
providers:
  # the main one
  acme:
    type: acme
    title: Work # shown in lists
    base_url: https://${ACME_HOST}/v1
    account: home
    accounts:
      # the first account
      work:
        title: Work
        api_key: ${ACME_WORK_KEY}
        priority: 0
      # the second account
      home:
        title: Home # at home
        key_env: ACME_HOME_KEY
        priority: 1
  # the spare one
  other:
    type: acme
    title: Other
models:
  overrides:
    # limits of the main one
    acme:
      _default:
        model_family: ${ACME_FAMILY} # read from the environment
    other:
      _default:
        context_window: 1000
context:
  compression:
    model_thresholds:
      # the main one's first model
      acme:a1: 0.4
      other:a1: 0.6
picks:
  # picked by hand
  provider: acme
  account: home
`

func TestRenamesKeepTheFile(t *testing.T) {
	cfg, p, path := naming(t)
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_WORK_KEY", "a-work-key-of-some-length")
	t.Setenv("ACME_FAMILY", "claude-sonnet")
	ctx := context.Background()
	before := filed(t, cfg, path, named)
	// The provider takes the key its title makes in place, and every table and setting that named it follows it in place
	to, err := p.Rename(ctx, cfg, "acme", "Work")
	if err != nil || to != "work" {
		t.Fatalf("renamed to %q: %v", to, err)
	}
	want := replaced(t, before, "\n  acme:\n", "\n  work:\n", "\n    acme:\n      _default:", "\n    work:\n      _default:", "acme:a1", "work:a1",
		"provider: acme", "provider: work")
	if got := reread(t, path); got != want {
		t.Fatalf("renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// An account takes the key its new title makes in place, the provider's choice of it and the setting that picks it following it
	before = reread(t, path)
	account, err := p.RenameAccount(ctx, cfg, "work", "home", "House")
	if err != nil || account != "house" {
		t.Fatalf("account renamed to %q: %v", account, err)
	}
	want = replaced(t, before, "\n      home:\n", "\n      house:\n", "title: Home #", "title: House #", "\n    account: home\n", "\n    account: house\n",
		"\n  account: home\n", "\n  account: house\n")
	if got := reread(t, path); got != want {
		t.Fatalf("account renamed, the file reads\n%s\nrather than\n%s", got, want)
	}
	// What is read for use reads every reference as its variable, under the new names
	instance, ok := p.Instance(cfg, "work")
	switch {
	case !ok || instance.Account != "house" || !instance.Pinned || instance.Spec.BaseURL != "https://acme.example/v1":
		t.Fatalf("the renamed provider reads %+v", instance)
	case instance.AccountTitle("house") != "House":
		t.Fatalf("the renamed account is shown as %q", instance.AccountTitle("house"))
	case cfg.GetString("models.overrides.work._default.model_family") != "claude-sonnet":
		t.Fatalf("the limits carried over read %v", cfg.Get("models.overrides.work"))
	}
	// A title that makes the key the provider has changes the title alone
	before = reread(t, path)
	if to, err := p.Rename(ctx, cfg, "work", "WORK"); err != nil || to != "work" {
		t.Fatalf("retitled to %q: %v", to, err)
	}
	if got, want := reread(t, path), replaced(t, before, "title: Work # shown", "title: WORK # shown"); got != want {
		t.Fatalf("retitled, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestRenameRefusals(t *testing.T) {
	cfg, p, path := naming(t)
	ctx := context.Background()
	before := filed(t, cfg, path, named)
	for name, rename := range map[string]func() error{
		"a key that is no name": func() error { return p.Rekey(ctx, cfg, "acme", "Not a key") },
		"a key another has":     func() error { return p.Rekey(ctx, cfg, "acme", "other") },
		"a provider not there":  func() error { return p.Rekey(ctx, cfg, "nobody", "someone") },
		"an account key taken":  func() error { return p.RekeyAccount(ctx, cfg, "acme", "home", "work") },
		"an account not there":  func() error { return p.RekeyAccount(ctx, cfg, "acme", "away", "gone") },
		"an empty account name": func() error { _, err := p.RenameAccount(ctx, cfg, "acme", "home", " "); return err },
	} {
		if err := rename(); err == nil {
			t.Fatalf("%s was taken", name)
		}
		if got := reread(t, path); got != before {
			t.Fatalf("refused, %s changed the file:\n%s", name, got)
		}
	}
	// A key given whole is kept as given, the title as it is
	if err := p.Rekey(ctx, cfg, "acme", "main"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n", "\n  main:\n", "\n    acme:\n      _default:", "\n    main:\n      _default:",
		"acme:a1", "main:a1", "provider: acme", "provider: main"); got != want {
		t.Fatalf("rekeyed, the file reads\n%s\nrather than\n%s", got, want)
	}
}

func TestRenameCarriesDottedModels(t *testing.T) {
	cfg, p, path := naming(t)
	ctx := context.Background()
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    title: Work\ncontext:\n  compression:\n    model_thresholds:\n"+
		"      # the first model\n      acme:a1: 0.4\n      acme:a1.5: 0.3\n      other:a1: 0.6\n")
	if _, err := p.Rename(ctx, cfg, "acme", "Work"); err != nil {
		t.Fatal(err)
	}
	thresholds, _ := cfg.Get(contextsconfig.ModelThresholds).(map[string]any)
	if got := slices.Sorted(maps.Keys(thresholds)); !slices.Equal(got, []string{"other:a1", "work:a1", "work:a1.5"}) {
		t.Fatalf("the thresholds are of %v", got)
	}
	// The entry a key can name is renamed in place, comment and all; the one with a dot in its name goes with it in a write of the table
	if text := reread(t, path); !strings.Contains(text, "# the first model\n      work:a1: 0.4\n") || strings.Contains(text, "acme:") {
		t.Fatalf("renamed, the file reads\n%s", text)
	}
}

func TestPutBackAsWritten(t *testing.T) {
	address := provider.Written{As: "https://${HOST}/v1/", Read: "https://h.test/v1/"}
	model := provider.Written{As: "${MODEL}", Read: "gpt-4"}
	for _, each := range []struct {
		written    provider.Written
		text, want string
	}{
		{address, "https://h.test/v1/", "https://${HOST}/v1/"},
		{address, "https://h.test/v1", "https://${HOST}/v1"},
		{address, "https://h.test/v1/models", "https://${HOST}/v1/models"},
		{address, "https://h.test/v1?key=1", "https://${HOST}/v1?key=1"},
		{address, "https://h.test/v10", "https://h.test/v10"},
		{address, "https://other.test/v1", "https://other.test/v1"},
		{model, "gpt-4", "${MODEL}"},
		{model, "gpt-4o", "gpt-4o"},
		{provider.Written{As: "a", Read: "a"}, "a", "a"},
		{provider.Written{}, "anything", "anything"},
	} {
		if got := each.written.Put(each.text); got != each.want {
			t.Fatalf("%+v puts %q back as %q rather than %q", each.written, each.text, got, each.want)
		}
	}
}

func TestShownAsWritten(t *testing.T) {
	cfg, p, path := naming(t)
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_TEAM", "Platform")
	t.Setenv("ACME_MODEL", "a2")
	t.Setenv("ICEBATH_TEST_ACME_KEY", "a-key-of-some-length")
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    title: ${ACME_TEAM} models\n    base_url: https://${ACME_HOST}/v1\n"+
		"    default_model: ${ACME_MODEL}\n    models:\n      - a1\n      - ${ACME_MODEL}\n    accounts:\n      work:\n        title: ${ACME_TEAM} work\n"+
		"        api_key: a-key-of-some-length\n")
	instance, ok := p.Instance(cfg, "acme")
	if !ok {
		t.Fatal("no provider")
	}
	// Read for use, every reference is its variable
	if instance.Spec.BaseURL != "https://acme.example/v1" || instance.Spec.DefaultModel != "a2" || !slices.Equal(instance.Models, []string{"a1", "a2"}) {
		t.Fatalf("read for use: %+v", instance)
	}
	// Shown, every reference is as written, and an address made from the provider's keeps it too
	switch {
	case instance.Label() != "${ACME_TEAM} models":
		t.Fatalf("shown as %q", instance.Label())
	case instance.AccountTitle("work") != "${ACME_TEAM} work":
		t.Fatalf("the account is shown as %q", instance.AccountTitle("work"))
	case instance.Address.Put(instance.Spec.BaseURL) != "https://${ACME_HOST}/v1":
		t.Fatalf("the address is shown as %q", instance.Address.Put(instance.Spec.BaseURL))
	case instance.Address.Put(instance.Spec.BaseURL+"/models") != "https://${ACME_HOST}/v1/models":
		t.Fatalf("its listing is shown as %q", instance.Address.Put(instance.Spec.BaseURL+"/models"))
	case instance.Model.Put(instance.Spec.DefaultModel) != "${ACME_MODEL}":
		t.Fatalf("the default model is shown as %q", instance.Model.Put(instance.Spec.DefaultModel))
	case !slices.Equal(instance.Listed, []string{"a1", "${ACME_MODEL}"}):
		t.Fatalf("the models are shown as %v", instance.Listed)
	}
	// A route of the provider connects to the address read for use and shows the one written
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	route, err := creds.Route(instance, "")
	if err != nil || route.BaseURL != "https://acme.example/v1" || route.Shown() != "https://${ACME_HOST}/v1" {
		t.Fatalf("the route goes to %q, shown as %q: %v", route.BaseURL, route.Shown(), err)
	}
}

func TestWritesKeepReferences(t *testing.T) {
	cfg, p, path := naming(t)
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_SOURCE", "ACME_OLD_KEY")
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    ignored:\n      - ${ACME_SOURCE}\n      - OTHER_KEY\n  other:\n    type: acme\n"+
		"models:\n  catalog:\n    excluded_providers:\n      - ${ACME_HIDDEN}\n")
	// The address is checked as it reads and kept as written
	if err := p.SetAddress(cfg, "acme", "https://${ACME_HOST}/v2/"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("providers.acme.base_url"); got != "https://${ACME_HOST}/v2" {
		t.Fatalf("the address is kept as %v", got)
	}
	if instance, _ := p.Instance(cfg, "acme"); instance.Spec.BaseURL != "https://acme.example/v2" {
		t.Fatalf("the address reads as %q", instance.Spec.BaseURL)
	}
	// One whose variable is not set is refused, saying so and never the value of one that is
	err := p.SetAddress(cfg, "acme", "https://${ACME_NOWHERE}/v1")
	if err == nil || !strings.Contains(err.Error(), "ACME_NOWHERE is not set") || strings.Contains(err.Error(), "acme.example") {
		t.Fatalf("an address of nothing: %v", err)
	}
	if _, err := p.Add(cfg, "acme", "third", "", "https://${ACME_HOST}/v3"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("providers.third.base_url"); got != "https://${ACME_HOST}/v3" {
		t.Fatalf("a provider added keeps its address as %v", got)
	}
	// The places left out are changed one at a time from the list as written, an item named as it reads or as it is written
	ignored := func() []string { return cast.ToStringSlice(cfg.Stored("providers.acme.ignored")) }
	if changed, err := p.SetOutside(cfg, "acme", "NEW_KEY", false); err != nil || !changed {
		t.Fatalf("leaving a key out: %v %v", changed, err)
	}
	if got := ignored(); !slices.Equal(got, []string{"${ACME_SOURCE}", "OTHER_KEY", "NEW_KEY"}) {
		t.Fatalf("left out, the list holds %v", got)
	}
	if changed, err := p.SetOutside(cfg, "acme", "ACME_OLD_KEY", true); err != nil || !changed {
		t.Fatalf("taking a key again: %v %v", changed, err)
	}
	if got := ignored(); !slices.Equal(got, []string{"OTHER_KEY", "NEW_KEY"}) {
		t.Fatalf("taken again, the list holds %v", got)
	}
	// So are the providers the model list leaves out
	excluded := func() []string { return cast.ToStringSlice(cfg.Stored(modelsconfig.CatalogExcluded)) }
	if err := p.SetOffered(cfg, "other", false); err != nil {
		t.Fatal(err)
	}
	if got := excluded(); !slices.Equal(got, []string{"${ACME_HIDDEN}", "other"}) {
		t.Fatalf("left out of the list: %v", got)
	}
	if err := p.SetOffered(cfg, "other", true); err != nil {
		t.Fatal(err)
	}
	if got := excluded(); !slices.Equal(got, []string{"${ACME_HIDDEN}"}) {
		t.Fatalf("offered again: %v", got)
	}
}
