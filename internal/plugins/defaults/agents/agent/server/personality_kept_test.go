package server

import (
	"testing"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	agentprompt "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/prompt"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// TestRemovingAPersonalityKeepsTheVariableThatNamesIt verifies that removing a personality leaves the personality setting as written
// when the setting reads the personality from a variable in the profile's keys file. The variable still decides which personality new
// sessions get, and while it points at the removed personality, new sessions start without a personality. TestAgentCrudRPCsAndGuards
// verifies that a setting written with the personality's own name goes back to empty.
func TestRemovingAPersonalityKeepsTheVariableThatNamesIt(t *testing.T) {
	ctx := t.Context()
	w := newWindowRig(t)
	client := w.remoteClient(windowA)
	if _, err := client.SavePersonality(ctx, &agentv1.SavePersonalityRequest{Profile: "default",
		Personality: &agentv1.Personality{Name: "calm", Description: "Steady tone", SystemPrompt: "Stay calm."}}); err != nil {
		t.Fatalf("SavePersonality: %v", err)
	}
	settings := w.cfg.In("default")
	if err := settings.SaveEnv("TOUR_PERSONA", "calm"); err != nil {
		t.Fatal(err)
	}
	if err := settings.Set(agentconfig.Personality, "${TOUR_PERSONA}"); err != nil {
		t.Fatal(err)
	}
	if active := settings.GetString(agentconfig.Personality); active != "calm" {
		t.Fatalf("the personality setting reads %q, want calm from its variable", active)
	}
	removed, err := client.RemovePersonality(ctx, &agentv1.RemovePersonalityRequest{Profile: "default", Name: "calm"})
	if err != nil || !removed.GetRemoved() {
		t.Fatalf("RemovePersonality = (%v, %v), want Removed=true", removed, err)
	}
	if written := settings.Written(agentconfig.Personality); written != "${TOUR_PERSONA}" {
		t.Errorf("after the removal, the written personality setting = %v, want ${TOUR_PERSONA}", written)
	}
	if found, ok := agentprompt.Find(settings, settings.GetString(agentconfig.Personality)); ok {
		t.Errorf("after the removal, new sessions get the personality %q, want them to start without a personality", found.Name)
	}
}
