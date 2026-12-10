package app

import (
	"context"
	"strings"
	"testing"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// heldValues is a test settings service returning written values by default and resolved values when Raw is true.
type heldValues struct {
	configv1connect.ConfigServiceClient
	written, used map[string]string
}

func (h heldValues) Get(_ context.Context, request *configv1.GetRequest) (*configv1.GetResponse, error) {
	return &configv1.GetResponse{Setting: &configv1.Setting{Key: request.GetKey(), Value: h.written[request.GetKey()]}}, nil
}

func (h heldValues) Value(_ context.Context, request *configv1.ValueRequest) (*configv1.ValueResponse, error) {
	values := h.written
	if request.GetRaw() {
		values = h.used
	}
	json, ok := values[request.GetKey()]
	return &configv1.ValueResponse{Found: ok, Json: json}, nil
}

// TestSettingsAreReadForUse verifies that modelAt resolves the effort-list model from evaluated settings while preserving the written model name.
func TestSettingsAreReadForUse(t *testing.T) {
	d := &desk{settings: heldValues{
		written: map[string]string{agentconfig.Provider: `"${PROVIDER}"`, agentconfig.Model: `"${MODEL}"`},
		used:    map[string]string{agentconfig.Provider: `"acme"`, agentconfig.Model: `"a1"`},
	}}
	name, model, shown := d.modelAt(t.Context(), "work", agentconfig.ReasoningEffort)
	if name != "acme" || model != "a1" || shown != "${MODEL}" {
		t.Fatalf("modelAt() = (%s, %s, %s), want (acme, a1, ${MODEL})", name, model, shown)
	}
	// follow reads the breadcrumb toggle; an empty or null value enables breadcrumbs.
	for value, want := range map[string]bool{`"false"`: false, "false": false, `"true"`: true, "true": true, "null": true, "": true} {
		d.follow(nil, value)
		if d.crumbs != want {
			t.Errorf("follow(%q) set crumbs = %v, want %v", value, d.crumbs, want)
		}
	}
}

// TestPersonalitiesAreToldAsWritten verifies that ${NAME} personality references display verbatim and are preserved on personality removal.
func TestPersonalitiesAreToldAsWritten(t *testing.T) {
	if said := personaState("${PERSONA}", "calm"); !strings.Contains(said, "${PERSONA}") {
		t.Errorf("personaState() = %q, want ${PERSONA} preserved", said)
	}
	if said := personaState("calm", "calm"); said != "New sessions use this personality." {
		t.Errorf("personaState() = %q, want active message", said)
	}
	if said := personaState("", "calm"); said != "New sessions don't use this personality." {
		t.Errorf("personaState() = %q, want inactive message", said)
	}
	if text, inUse := personaRemoval("${PERSONA}", "calm"); inUse || !strings.Contains(text, "${PERSONA}") {
		t.Errorf("personaRemoval() = (%q, %v), want inUse=false and ${PERSONA} preserved", text, inUse)
	}
	if _, inUse := personaRemoval("calm", "calm"); !inUse {
		t.Error("personaRemoval() returned inUse=false for active personality")
	}
}
