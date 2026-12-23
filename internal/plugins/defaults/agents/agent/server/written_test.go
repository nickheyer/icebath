package server_test

import (
	"context"
	"strings"
	"testing"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	providerconfig "github.com/lotekrelay/icebath/v2/internal/provider/config"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Configured env-var model references (${NAME}) remain literal in the API, /status, and editor choice titles while resolving at execution.
func TestModelsAreToldAsWritten(t *testing.T) {
	agent, cfg, store, wires, id := chatting(t)
	wires.Register(&taped{})
	settings := cfg.In("default")
	t.Setenv("ICEBATH_TEST_DEFAULT_MODEL", "a3")
	t.Setenv("ICEBATH_TEST_MAIN_MODEL", "a2")
	// Provider default model specified as an env-var reference.
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "${ICEBATH_TEST_DEFAULT_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if name, model := agent.Answers().Main(settings); name != "acme" || model != "${ICEBATH_TEST_DEFAULT_MODEL}" {
		t.Errorf("Answers().Main() = (%q, %q), want provider %q and literal %q", name, model, "acme", "${ICEBATH_TEST_DEFAULT_MODEL}")
	}
	said, err := agent.Status(id, true)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, "`${ICEBATH_TEST_DEFAULT_MODEL}`") || strings.Contains(said, "`a3`") {
		t.Errorf("/status = %q", said)
	}
	// Opening the session binds it to the model the profile names now. /status only reads it, so it opens nothing.
	_, done, err := agent.Bind(context.Background(), settings, id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	done()
	// Agent model and provider model list specified as env-var references.
	if err := settings.Set(agentconfig.Model, "${ICEBATH_TEST_MAIN_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.Models, []string{"${ICEBATH_TEST_MAIN_MODEL}", "a1"}); err != nil {
		t.Fatal(err)
	}
	if _, model := agent.Answers().Main(settings); model != "${ICEBATH_TEST_MAIN_MODEL}" {
		t.Errorf("Answers().Main() returned %q, want ${ICEBATH_TEST_MAIN_MODEL}", model)
	}
	// Existing session retains its bound literal model reference after profile changes.
	if said, err = agent.Status(id, true); err != nil || !strings.Contains(said, "`${ICEBATH_TEST_DEFAULT_MODEL}`") ||
		strings.Contains(said, "${ICEBATH_TEST_MAIN_MODEL}") || strings.Contains(said, "`a3`") {
		t.Errorf("existing session /status = %q, err=%v", said, err)
	}
	// New sessions inherit the updated profile model reference.
	made, err := store.Create(context.Background(), &sessionsv1.Session{Directory: t.TempDir(), Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	if said, err = agent.Status(made.GetId(), true); err != nil || !strings.Contains(said, "`${ICEBATH_TEST_MAIN_MODEL}`") || strings.Contains(said, "`a2`") {
		t.Errorf("new session /status = %q, err=%v", said, err)
	}
	session, err := store.Get(context.Background(), made.GetId())
	if err != nil {
		t.Fatal(err)
	}
	options := agent.Editors().Options(settings, session)
	if len(options) == 0 || options[0].ID != "model" {
		t.Fatalf("got editor options %+v, want model option first", options)
	}
	picking := options[0]
	var titles []string
	for _, choice := range picking.Choices {
		titles = append(titles, choice.Value+" as "+choice.Title)
	}
	// Editor choices bind resolved model values while displaying unexpanded setting titles.
	if picking.Value != "acme/a2" || len(titles) != 2 || titles[0] != "acme/a2 as ${ICEBATH_TEST_MAIN_MODEL}" || titles[1] != "acme/a1 as a1" {
		t.Errorf("got model choices %q at %q", titles, picking.Value)
	}
}
