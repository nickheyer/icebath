package server_test

import (
	"context"
	"strings"
	"testing"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	providerconfig "github.com/nickheyer/icebath/v2/internal/provider/config"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The model a session runs on is told as the settings write it, ${NAME} and all, to the API, in /status and to editors, while the session
// runs on what the variable holds
func TestModelsAreToldAsWritten(t *testing.T) {
	agent, cfg, store, wires, id := chatting(t)
	wires.Register(&taped{})
	settings := cfg.In("default")
	t.Setenv("ICEBATH_TEST_DEFAULT_MODEL", "a3")
	t.Setenv("ICEBATH_TEST_MAIN_MODEL", "a2")
	// The default model of the provider, written as a reference
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.DefaultModel, "${ICEBATH_TEST_DEFAULT_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if name, model := agent.Answers().Main(settings); name != "acme" || model != "${ICEBATH_TEST_DEFAULT_MODEL}" {
		t.Errorf("the API reports that the profile answers with model %q from provider %q", model, name)
	}
	said, err := agent.Status(id)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(said, "`${ICEBATH_TEST_DEFAULT_MODEL}`") || strings.Contains(said, "`a3`") {
		t.Errorf("/status says %q", said)
	}
	// The model new sessions use and the models picked for the provider, written as references
	if err := settings.Set(agentconfig.Model, "${ICEBATH_TEST_MAIN_MODEL}"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(providerconfig.Key+".acme."+providerconfig.Models, []string{"${ICEBATH_TEST_MAIN_MODEL}", "a1"}); err != nil {
		t.Fatal(err)
	}
	if _, model := agent.Answers().Main(settings); model != "${ICEBATH_TEST_MAIN_MODEL}" {
		t.Errorf("the API is told the profile answers with %q", model)
	}
	// The session that ran keeps the model it was fixed with, as written, whatever the profile says later
	if said, err = agent.Status(id); err != nil || !strings.Contains(said, "`${ICEBATH_TEST_DEFAULT_MODEL}`") ||
		strings.Contains(said, "${ICEBATH_TEST_MAIN_MODEL}") || strings.Contains(said, "`a3`") {
		t.Errorf("/status of the session that ran says %q, %v", said, err)
	}
	// A session made after the change takes the profile's model as written
	made, err := store.Create(context.Background(), &sessionsv1.Session{Directory: t.TempDir(), Profile: "default", Source: "testapp"})
	if err != nil {
		t.Fatal(err)
	}
	if said, err = agent.Status(made.GetId()); err != nil || !strings.Contains(said, "`${ICEBATH_TEST_MAIN_MODEL}`") || strings.Contains(said, "`a2`") {
		t.Errorf("/status says %q, %v", said, err)
	}
	session, err := store.Get(context.Background(), made.GetId())
	if err != nil {
		t.Fatal(err)
	}
	options := agent.Editors().Options(settings, session)
	if len(options) == 0 || options[0].ID != "model" {
		t.Fatalf("an editor is offered %+v", options)
	}
	picking := options[0]
	var titles []string
	for _, choice := range picking.Choices {
		titles = append(titles, choice.Value+" as "+choice.Title)
	}
	// Each choice holds the session to the model the variable holds, and is titled as the settings write it
	if picking.Value != "acme/a2" || len(titles) != 2 || titles[0] != "acme/a2 as ${ICEBATH_TEST_MAIN_MODEL}" || titles[1] != "acme/a1 as a1" {
		t.Errorf("an editor is offered %q at %q", titles, picking.Value)
	}
}
