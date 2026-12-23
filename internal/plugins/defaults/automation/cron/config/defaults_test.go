package config

import (
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/provider"
)

// The jobs' default provider and model follow provider renames and removals without renaming the persisted cron.model_provider key.
func TestTheJobsDefaultModelFollowsItsProvider(t *testing.T) {
	cfg := config.New(t.TempDir())
	Register(cfg, nil)
	values := map[string]any{Provider: "beta", Model: "vendor/model-a"}
	renamed, moved := provider.Carry(cfg, values, provider.Change{Provider: "beta", To: "gamma"})
	if !moved || renamed[Provider] != "gamma" || renamed[Model] != "vendor/model-a" {
		t.Fatalf("after beta became gamma the jobs' defaults are %v (moved %v), want gamma and the model kept", renamed, moved)
	}
	removed, moved := provider.Carry(cfg, values, provider.Change{Provider: "beta"})
	if _, held := removed[Provider]; !moved || held {
		t.Fatalf("after beta was removed the jobs' defaults are %v (moved %v), want the provider gone", removed, moved)
	}
	if _, held := removed[Model]; held {
		t.Fatalf("after beta was removed the jobs' default model %v stays, to run on another provider", removed[Model])
	}
}
