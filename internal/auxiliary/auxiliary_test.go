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
