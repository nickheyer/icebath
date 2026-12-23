package profile

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
)

// Summarize returns the configured model and provider without expanding environment variables.
func TestTheModelIsSummedUpAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent", Settings: []config.Setting{
		{Key: agentconfig.Model, Title: "Model", Default: ""},
		{Key: agentconfig.Provider, Title: "Provider", Default: ""},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_MODEL", "a-model-never-shown")
	if err := cfg.Set(agentconfig.Model, "${ICEBATH_TEST_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(agentconfig.Provider, "acme"); err != nil {
		t.Fatal(err)
	}
	if got := (registrant{}).Summarize(cfg); got.Model != "${ICEBATH_TEST_MODEL}" || got.Provider != "acme" {
		t.Fatalf("Summarize(cfg) = %+v, want ${ICEBATH_TEST_MODEL} and acme", got)
	}
}
