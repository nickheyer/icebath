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

	"github.com/lotekrelay/icebath/v2/internal/config"
	contextsconfig "github.com/lotekrelay/icebath/v2/internal/contexts/config"
	"github.com/lotekrelay/icebath/v2/internal/credentials"
	modelsconfig "github.com/lotekrelay/icebath/v2/internal/models/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
)

// naming creates a test profile with providers, model overrides, compression thresholds, and picker settings.
func naming(t *testing.T) (*config.Config, *provider.Provider, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	cfg := config.New(dir)
	p := provider.New(cfg)
	p.Register(specs{})
	modelsconfig.Register(cfg, providerconfig.PickProvider)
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

// filed writes text to path and triggers a config write so formatting matches icebath output.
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

// replaced applies unique literal string substitutions in text.
func replaced(t *testing.T, text string, pairs ...string) string {
	t.Helper()
	for i := 0; i+1 < len(pairs); i += 2 {
		if n := strings.Count(text, pairs[i]); n != 1 {
			t.Fatalf("expected 1 match for %q, found %d:\n%s", pairs[i], n, text)
		}
		text = strings.Replace(text, pairs[i], pairs[i+1], 1)
	}
	return text
}

// named is a fixture config.yaml containing comments, variable references, overrides, and pickers.
const named = `# Profile providers
providers:
  # (primary provider)
  acme:
    type: acme
    title: Work # shown in lists
    base_url: https://${ACME_HOST}/v1
    account: home
    accounts:
      # (first account)
      work:
        title: Work
        api_key: ${ACME_WORK_KEY}
        priority: 0
      # (second account)
      home:
        title: Home # at home
        key_env: ACME_HOME_KEY
        priority: 1
  # (spare provider)
  other:
    type: acme
    title: Other
models:
  overrides:
    # (primary provider limits)
    acme:
      _default:
        supports_tools: true # explicit setting
    other:
      _default:
        context_window: 1000
context:
  compression:
    model_thresholds:
      # (primary provider first model)
      acme:a1: 0.4
      other:a1: 0.6
picks:
  # (explicit selection)
  provider: acme
  account: home
`

func TestRenamesKeepTheFile(t *testing.T) {
	cfg, p, path := naming(t)
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_WORK_KEY", "a-work-key-of-some-length")
	ctx := context.Background()
	before := filed(t, cfg, path, named)
	// Renaming the provider updates its key and all referencing settings and tables in place.
	to, err := p.Rename(ctx, cfg, "acme", "Work")
	if err != nil || to != "work" {
		t.Fatalf("renamed to %q: %v", to, err)
	}
	want := replaced(t, before, "\n  acme:\n", "\n  work:\n", "\n    acme:\n      _default:", "\n    work:\n      _default:", "acme:a1", "work:a1",
		"provider: acme", "provider: work")
	if got := reread(t, path); got != want {
		t.Fatalf("renamed provider file:\n%s\nwant:\n%s", got, want)
	}
	// Renaming an account updates its key, the provider's active selection, and picker settings in place.
	before = reread(t, path)
	account, err := p.RenameAccount(ctx, cfg, "work", "home", "House")
	if err != nil || account != "house" {
		t.Fatalf("account renamed to %q: %v", account, err)
	}
	want = replaced(t, before, "\n      home:\n", "\n      house:\n", "title: Home #", "title: House #", "\n    account: home\n", "\n    account: house\n",
		"\n  account: home\n", "\n  account: house\n")
	if got := reread(t, path); got != want {
		t.Fatalf("renamed account file:\n%s\nwant:\n%s", got, want)
	}
	// Verify expanded runtime values under the renamed keys.
	instance, ok := p.Instance(cfg, "work")
	switch {
	case !ok || instance.Account != "house" || !instance.Pinned || instance.Spec.BaseURL != "https://acme.example/v1":
		t.Fatalf("renamed provider instance = %+v", instance)
	case instance.AccountTitle("house") != "House":
		t.Fatalf("renamed account title = %q", instance.AccountTitle("house"))
	case !cfg.GetBool("models.overrides.work._default.supports_tools"):
		t.Fatalf("carried-over override = %v", cfg.Get("models.overrides.work"))
	}
	// Renaming to a title that hashes to the same key updates only the title.
	before = reread(t, path)
	if to, err := p.Rename(ctx, cfg, "work", "WORK"); err != nil || to != "work" {
		t.Fatalf("retitled to %q: %v", to, err)
	}
	if got, want := reread(t, path), replaced(t, before, "title: Work # shown", "title: WORK # shown"); got != want {
		t.Fatalf("retitled file:\n%s\nwant:\n%s", got, want)
	}
}

func TestRenameRefusals(t *testing.T) {
	cfg, p, path := naming(t)
	ctx := context.Background()
	before := filed(t, cfg, path, named)
	for name, rename := range map[string]func() error{
		"invalid provider key":  func() error { return p.Rekey(ctx, cfg, "acme", "Not a key") },
		"duplicate provider":    func() error { return p.Rekey(ctx, cfg, "acme", "other") },
		"missing provider":      func() error { return p.Rekey(ctx, cfg, "nobody", "someone") },
		"duplicate account key": func() error { return p.RekeyAccount(ctx, cfg, "acme", "home", "work") },
		"missing account":       func() error { return p.RekeyAccount(ctx, cfg, "acme", "away", "gone") },
		"empty account title":   func() error { _, err := p.RenameAccount(ctx, cfg, "acme", "home", " "); return err },
	} {
		if err := rename(); err == nil {
			t.Fatalf("%s unexpectedly succeeded", name)
		}
		if got := reread(t, path); got != before {
			t.Fatalf("rejected %s modified the file:\n%s", name, got)
		}
	}
	// Rekey changes the key while preserving the existing title.
	if err := p.Rekey(ctx, cfg, "acme", "main"); err != nil {
		t.Fatal(err)
	}
	if got, want := reread(t, path), replaced(t, before, "\n  acme:\n", "\n  main:\n", "\n    acme:\n      _default:", "\n    main:\n      _default:",
		"acme:a1", "main:a1", "provider: acme", "provider: main"); got != want {
		t.Fatalf("rekeyed file:\n%s\nwant:\n%s", got, want)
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
		t.Fatalf("threshold keys = %v", got)
	}
	// Non-dotted entries rename in place with comments intact, while dotted entries are rewritten in the table.
	if text := reread(t, path); !strings.Contains(text, "# the first model\n      work:a1: 0.4\n") || strings.Contains(text, "acme:") {
		t.Fatalf("unexpected file after dotted rename:\n%s", text)
	}
}

func TestPutBackAsWritten(t *testing.T) {
	address := provider.Written{As: "https://${HOST}/v1/", Read: "https://h.test/v1/"}
	model := provider.Written{As: "${MODEL}", Read: "model-a"}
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
		{model, "model-a", "${MODEL}"},
		{model, "model-ab", "model-ab"},
		{provider.Written{As: "a", Read: "a"}, "a", "a"},
		{provider.Written{}, "anything", "anything"},
	} {
		if got := each.written.Put(each.text); got != each.want {
			t.Fatalf("%+v.Put(%q) = %q, want %q", each.written, each.text, got, each.want)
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
		t.Fatal("missing provider")
	}
	// Expanded values resolve env references for runtime use.
	if instance.Spec.BaseURL != "https://acme.example/v1" || instance.Model.Read != "a2" || !slices.Equal(instance.Models, []string{"a1", "a2"}) {
		t.Fatalf("expanded instance = %+v", instance)
	}
	// Display values preserve raw ${VAR} references.
	switch {
	case instance.Label() != "${ACME_TEAM} models":
		t.Fatalf("label = %q", instance.Label())
	case instance.AccountTitle("work") != "${ACME_TEAM} work":
		t.Fatalf("account title = %q", instance.AccountTitle("work"))
	case instance.Address.Put(instance.Spec.BaseURL) != "https://${ACME_HOST}/v1":
		t.Fatalf("shown address = %q", instance.Address.Put(instance.Spec.BaseURL))
	case instance.Address.Put(instance.Spec.BaseURL+"/models") != "https://${ACME_HOST}/v1/models":
		t.Fatalf("shown models URL = %q", instance.Address.Put(instance.Spec.BaseURL+"/models"))
	case instance.Model.Put(instance.Model.Read) != "${ACME_MODEL}":
		t.Fatalf("shown default model = %q", instance.Model.Put(instance.Model.Read))
	case !slices.Equal(instance.Listed, []string{"a1", "${ACME_MODEL}"}):
		t.Fatalf("listed models = %v", instance.Listed)
	}
	// Route connects using expanded BaseURL while Shown preserves the raw reference.
	creds := credentials.New()
	creds.Register(credentials.Keyed{Provider: "acme", Variables: []string{"ICEBATH_TEST_ACME_KEY"}})
	route, err := creds.Route(context.Background(), instance, "", nil)
	if err != nil || route.BaseURL != "https://acme.example/v1" || route.Shown() != "https://${ACME_HOST}/v1" {
		t.Fatalf("route BaseURL = %q, Shown = %q, err = %v", route.BaseURL, route.Shown(), err)
	}
}

func TestWritesKeepReferences(t *testing.T) {
	cfg, p, path := naming(t)
	t.Setenv("ACME_HOST", "acme.example")
	t.Setenv("ACME_SOURCE", "ACME_OLD_KEY")
	t.Setenv("ACME_PICKED", "a1")
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    ignored:\n      - ${ACME_SOURCE}\n      - OTHER_KEY\n  other:\n    type: acme\n"+
		"    models:\n      - ${ACME_PICKED}\n")
	// Address is validated expanded and stored with raw references intact.
	if _, err := p.SetAddress(context.Background(), cfg, "acme", "https://${ACME_HOST}/v2/", nil); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("providers.acme.base_url"); got != "https://${ACME_HOST}/v2" {
		t.Fatalf("stored base_url = %v", got)
	}
	if instance, _ := p.Instance(cfg, "acme"); instance.Spec.BaseURL != "https://acme.example/v2" {
		t.Fatalf("expanded BaseURL = %q", instance.Spec.BaseURL)
	}
	// Unset env references fail validation without leaking values of other variables.
	_, err := p.SetAddress(context.Background(), cfg, "acme", "https://${ACME_NOWHERE}/v1", nil)
	if err == nil || !strings.Contains(err.Error(), "ACME_NOWHERE is not set") || strings.Contains(err.Error(), "acme.example") {
		t.Fatalf("unexpected unset-var error: %v", err)
	}
	if _, err := p.Add(cfg, "acme", "third", "", "https://${ACME_HOST}/v3"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Stored("providers.third.base_url"); got != "https://${ACME_HOST}/v3" {
		t.Fatalf("added provider base_url = %v", got)
	}
	// SetOutside preserves raw references on untouched list entries.
	ignored := func() []string { return cast.ToStringSlice(cfg.Stored("providers.acme.ignored")) }
	if changed, err := p.SetOutside(cfg, "acme", "NEW_KEY", false); err != nil || !changed {
		t.Fatalf("SetOutside disable: changed=%v err=%v", changed, err)
	}
	if got := ignored(); !slices.Equal(got, []string{"${ACME_SOURCE}", "OTHER_KEY", "NEW_KEY"}) {
		t.Fatalf("ignored = %v", got)
	}
	if changed, err := p.SetOutside(cfg, "acme", "ACME_OLD_KEY", true); err != nil || !changed {
		t.Fatalf("SetOutside enable: changed=%v err=%v", changed, err)
	}
	if got := ignored(); !slices.Equal(got, []string{"OTHER_KEY", "NEW_KEY"}) {
		t.Fatalf("ignored = %v", got)
	}
	// SetOffered preserves selected models while hiding/unhiding the provider.
	offered := func() []string { return cast.ToStringSlice(cfg.Stored("providers.other.models")) }
	if err := p.SetOffered(cfg, "other", false); err != nil {
		t.Fatal(err)
	}
	if got := offered(); !slices.Equal(got, []string{providerconfig.NoModels, "${ACME_PICKED}"}) {
		t.Fatalf("hidden models = %v", got)
	}
	if err := p.SetOffered(cfg, "other", true); err != nil {
		t.Fatal(err)
	}
	if got := offered(); !slices.Equal(got, []string{"${ACME_PICKED}"}) {
		t.Fatalf("unhidden models = %v", got)
	}
}

type recordFollower struct {
	seen []provider.Change
}

func (*recordFollower) Specs() []provider.Spec { return nil }

func (f *recordFollower) Follow(_ context.Context, _ *config.Config, change provider.Change) ([]string, error) {
	f.seen = append(f.seen, change)
	return []string{"recorded"}, nil
}

func TestRegisteredFollowerReceivesChanges(t *testing.T) {
	cfg, p, path := naming(t)
	ctx := context.Background()
	filed(t, cfg, path, "providers:\n  acme:\n    type: acme\n    title: Work\n")
	follower := &recordFollower{}
	p.Register(follower)
	if _, err := p.Rename(ctx, cfg, "acme", "Main"); err != nil {
		t.Fatal(err)
	}
	want := []provider.Change{{Provider: "acme", To: "main"}}
	if !slices.Equal(follower.seen, want) {
		t.Fatalf("follower changes = %+v, want %+v", follower.seen, want)
	}
}
