package auxiliary

import (
	"testing"

	auxiliaryconfig "github.com/nickheyer/icebath/v2/internal/auxiliary/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
)

// A helper task whose provider the profile no longer has names that provider as the settings write it, ${NAME} and all
func TestAMissingProviderIsNamedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	task := Task{Name: "decompose"}
	cfg.Register(config.Sections{{Key: auxiliaryconfig.Key, Title: "Helper models", Settings: []config.Setting{
		{Key: task.Key(auxiliaryconfig.Provider), Title: "Provider", Default: ""},
		{Key: task.Key(auxiliaryconfig.Model), Title: "Model", Default: ""},
		{Key: task.Key(auxiliaryconfig.ReasoningEffort), Title: "Effort", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_PROVIDER", "gone-provider")
	if err := cfg.Set(task.Key(auxiliaryconfig.Provider), "${ICEBATH_TEST_PROVIDER}"); err != nil {
		t.Fatal(err)
	}
	if held := Held(cfg, &provider.Registry{}, task.Name); held.Missing != "${ICEBATH_TEST_PROVIDER}" || held.Provider != "" {
		t.Fatalf("the task is held to %+v", held)
	}
}

func TestFreeOnlyBlocksPaidMainModelInAutoAndExplicitFallbacks(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: auxiliaryconfig.Key, Title: "Helper models", Settings: []config.Setting{
		{Key: auxiliaryconfig.FreeOnly, Title: "Free models only", Default: false},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Set(auxiliaryconfig.FreeOnly, true); err != nil {
		t.Fatal(err)
	}

	providers := &provider.Registry{}
	providers.Register(testSpecs{specs: []provider.Spec{
		{Name: "kind-paid", DisplayName: "Paid kind"},
		{Name: "kind-local", DisplayName: "Local kind", Local: true},
	}})
	tasks := &Registry{}
	task := Task{Name: "title_generation"}
	ctx := t.Context()

	paidClient := &Client{
		Tasks:     tasks,
		Config:    cfg,
		Providers: providers,
		Main:      provider.Route{Provider: "kind-paid", Spec: "kind-paid", Model: "model-a"},
	}
	if got := paidClient.auto(ctx, task, ""); len(got) != 0 {
		t.Fatalf("auto() with FreeOnly=true returned paid main model: %+v", got)
	}
	if got := paidClient.fallbacks(ctx, task, settings{provider: "kind-other"}, true, ""); len(got) != 0 {
		t.Fatalf("explicit fallbacks() with FreeOnly=true returned paid main model: %+v", got)
	}

	localClient := &Client{
		Tasks:     tasks,
		Config:    cfg,
		Providers: providers,
		Main:      provider.Route{Provider: "kind-local", Spec: "kind-local", Model: "model-b"},
	}
	if got := localClient.auto(ctx, task, ""); len(got) != 1 || got[0].route.Model != "model-b" {
		t.Fatalf("auto() with FreeOnly=true should still allow local main model, got %+v", got)
	}
	if got := localClient.fallbacks(ctx, task, settings{provider: "kind-other"}, true, ""); len(got) != 1 || got[0].route.Model != "model-b" {
		t.Fatalf("explicit fallbacks() with FreeOnly=true should still allow local main model, got %+v", got)
	}
}

type testSpecs struct {
	specs []provider.Spec
}

func (s testSpecs) Specs() []provider.Spec { return s.specs }
