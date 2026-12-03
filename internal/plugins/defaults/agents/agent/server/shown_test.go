package server

import (
	"strings"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/credentials"
	delegationconfig "github.com/nickheyer/icebath/v2/internal/delegation/config"
	"github.com/nickheyer/icebath/v2/internal/models"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/internal/transport"
)

// The warning that the subagent model was refused names the model and the provider as the settings write them, ${NAME} and all
func TestTheRefusedSubagentModelIsNamedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: delegationconfig.Key, Title: "Subagents", Settings: []config.Setting{
		{Key: delegationconfig.Model, Title: "Model", Default: ""},
		{Key: delegationconfig.Provider, Title: "Provider", Default: ""},
		{Key: delegationconfig.Fallbacks, Title: "Fallbacks", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_MODEL", "secret-model-name")
	t.Setenv("ICEBATH_TEST_PROVIDER", "secret-provider-name")
	if err := cfg.Set(delegationconfig.Model, "${ICEBATH_TEST_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(delegationconfig.Provider, "${ICEBATH_TEST_PROVIDER}"); err != nil {
		t.Fatal(err)
	}
	// The refusal is found by the model the subagents asked for, which the variable names
	results := []*entry{{Status: "failed", Error: "secret-model-name is not a valid model ID"}}
	said := strings.Join((&Agent{}).modelRejected(cfg, results), "\n")
	if !strings.Contains(said, `"${ICEBATH_TEST_MODEL}"`) || !strings.Contains(said, `"${ICEBATH_TEST_PROVIDER}"`) ||
		strings.Contains(said, "secret-model-name") || strings.Contains(said, "secret-provider-name") {
		t.Fatalf("the warning says %q", said)
	}
}

// What a chat says of its reasoning effort and of what enter does while the agent works names a choice written as ${NAME} as it is
// written, while the session asks for what the variable gives; a choice written as it is is said by its title
func TestChoicesOfTheChatAreSaidAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: agentconfig.Key, Title: "Agent", Settings: []config.Setting{
		{Key: agentconfig.ReasoningEffort, Title: "Reasoning effort", Default: ""},
		{Key: agentconfig.BusyInputMode, Title: "Enter while busy", Default: agentconfig.BusySteer},
	}}})
	// The effort of a session is the one its model's row of Reasoning by model sets before the profile's, so the agent reads the route of
	// the session as every agent can: with the registries of the providers, their wires, their accounts and their models, none connected here
	providers := &provider.Registry{}
	catalog := models.New(cfg, providers)
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	a := &Agent{config: cfg, providers: providers, transports: &transport.Registry{}, credentials: &credentials.Registry{}, models: &catalog.Registry}
	r := &run{profile: "default"}
	if a.shownBusy(r) != agentconfig.BusyTitle(agentconfig.BusySteer) {
		t.Fatalf("the default is said as %q", a.shownBusy(r))
	}
	t.Setenv("ICEBATH_TEST_EFFORT", "high")
	t.Setenv("ICEBATH_TEST_BUSY", agentconfig.BusyQueue)
	if err := cfg.Set(agentconfig.ReasoningEffort, "${ICEBATH_TEST_EFFORT}"); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Set(agentconfig.BusyInputMode, "${ICEBATH_TEST_BUSY}"); err != nil {
		t.Fatal(err)
	}
	if a.ownEffort(r) != "high" || a.settings(r).GetString(agentconfig.BusyInputMode) != agentconfig.BusyQueue {
		t.Fatalf("the session asks for %q and %q", a.ownEffort(r), a.settings(r).GetString(agentconfig.BusyInputMode))
	}
	if a.shownEffort(r) != "${ICEBATH_TEST_EFFORT}" || a.shownBusy(r) != "${ICEBATH_TEST_BUSY}" {
		t.Fatalf("the chat says %q and %q", a.shownEffort(r), a.shownBusy(r))
	}
	// A subagent's own effort is said by its title, whatever the settings write
	r.effort = "low"
	if a.shownEffort(r) != effortWords("low") {
		t.Fatalf("a subagent's own effort is said as %q", a.shownEffort(r))
	}
}
