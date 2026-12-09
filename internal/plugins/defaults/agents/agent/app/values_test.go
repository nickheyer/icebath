package app

import (
	"context"
	"strings"
	"testing"

	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	configv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/config/v1/configv1connect"
)

// heldValues is a settings service that shows each value in its written form and answers a raw value request with the resolved value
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

// TestSettingsAreReadForUse checks that modelAt looks up the model for the effort list from the resolved settings, and shows the model
// name in its written form
func TestSettingsAreReadForUse(t *testing.T) {
	d := &desk{settings: heldValues{
		written: map[string]string{agentconfig.Provider: `"${PROVIDER}"`, agentconfig.Model: `"${MODEL}"`},
		used:    map[string]string{agentconfig.Provider: `"acme"`, agentconfig.Model: `"a1"`},
	}}
	name, model, shown := d.modelAt(t.Context(), "work", agentconfig.ReasoningEffort)
	if name != "acme" || model != "a1" || shown != "${MODEL}" {
		t.Fatalf("the model is %s %s, named %s", name, model, shown)
	}
	// follow reads the breadcrumb toggle. A toggle written as ${NAME} arrives as the text in its variable, and an empty or null value means on
	for value, want := range map[string]bool{`"false"`: false, "false": false, `"true"`: true, "true": true, "null": true, "": true} {
		d.follow(nil, value)
		if d.crumbs != want {
			t.Errorf("with %q the terminal's sessions are followed: %v", value, d.crumbs)
		}
	}
}

// TestPersonalitiesAreToldAsWritten checks the personality page sentences: a personality setting written as ${NAME} shows in its written
// form, and removing the personality leaves such a setting unchanged
func TestPersonalitiesAreToldAsWritten(t *testing.T) {
	if said := personaState("${PERSONA}", "calm"); !strings.Contains(said, "${PERSONA}") {
		t.Errorf("the page says %q", said)
	}
	if said := personaState("calm", "calm"); said != "New sessions use this personality." {
		t.Errorf("the page says %q", said)
	}
	if said := personaState("", "calm"); said != "New sessions don't use this personality." {
		t.Errorf("the page says %q", said)
	}
	if text, inUse := personaRemoval("${PERSONA}", "calm"); inUse || !strings.Contains(text, "${PERSONA}") {
		t.Errorf("removing asks %q and puts the setting back: %v", text, inUse)
	}
	if _, inUse := personaRemoval("calm", "calm"); !inUse {
		t.Error("removing the personality in use leaves new chats on it")
	}
}
