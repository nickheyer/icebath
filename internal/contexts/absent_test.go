package contexts

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// liveEngines stands for an extension running for the default profile that offers a context engine with one tool.
type liveEngines struct{}

func (liveEngines) Kinds() []Kind { return nil }

func (liveEngines) Live(profile string) []Kind {
	if profile != "default" {
		return nil
	}
	return []Kind{{Name: "recall", Tools: []tools.Def{{Name: "recall_search"}}}}
}

// TestEngineToolsOfAnExtensionAreAbsentUntilListed verifies that the tools of a context engine an extension offers are absent, so
// /doctor keeps their names, while Tools does not list them because no session of the profile has prepared its tools yet, and are listed
// and no longer absent once one has.
func TestEngineToolsOfAnExtensionAreAbsentUntilListed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	c := New(root, &tools.Registry{})
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	c.Register(liveEngines{})
	engines := &engineTools{host: c, profiles: map[string]bool{}}
	if _, ok := any(engines).(tools.Absentee); !ok {
		t.Fatal("engineTools is no tools.Absentee, so the tools host never asks it which names are absent")
	}
	cfg := root.In("default")
	for _, probe := range []struct {
		name       string
		sets, want bool
	}{{"recall_search", false, true}, {"RECALL_SEARCH", false, true}, {Toolset, true, true}, {Toolset, false, false}, {"other", true, false}} {
		if got := engines.Absent(cfg, probe.name, probe.sets); got != probe.want {
			t.Errorf("Absent(%q, sets %t) before any session prepared = %t, want %t", probe.name, probe.sets, got, probe.want)
		}
	}
	if sets, unnamed := engines.Asleep(cfg); !slices.Equal(sets, []string{Toolset}) || unnamed {
		t.Errorf("Asleep() before any session prepared = %v, %t, want [%s] and none unnamed", sets, unnamed, Toolset)
	}
	if engines.Absent(root.In("other"), "recall_search", false) {
		t.Error("Absent for a profile no extension offers the engine to = true, want false")
	}
	engines.Prepare(&tools.Env{Config: cfg})
	if !slices.ContainsFunc(engines.Tools(), func(def tools.Def) bool { return def.Name == "recall_search" }) {
		t.Fatal("Tools() after a session prepared does not list recall_search")
	}
	if engines.Absent(cfg, "recall_search", true) {
		t.Error("Absent(recall_search) once listed = true, want false")
	}
	if sets, unnamed := engines.Asleep(cfg); len(sets) > 0 || unnamed {
		t.Errorf("Asleep() once listed = %v, %t, want nothing", sets, unnamed)
	}
}
