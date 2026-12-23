package tools

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/memory"
	"github.com/lotekrelay/icebath/v2/internal/tools"
)

// liveServices stands for an extension running for the default profile that offers a memory service with one tool.
type liveServices struct{}

func (liveServices) Kinds() []memory.Kind { return nil }

func (liveServices) Live(profile string) []memory.Kind {
	if profile != "default" {
		return nil
	}
	return []memory.Kind{{Name: "vault", Tools: []tools.Def{{Name: "vault_recall"}}}}
}

// TestMemoryToolsOfAnExtensionAreAbsentUntilListed verifies that the tools of a memory service an extension offers are absent, so /doctor
// keeps their names, while Tools does not list them because no session of the profile has prepared its tools yet, and are listed and no
// longer absent once one has.
func TestMemoryToolsOfAnExtensionAreAbsentUntilListed(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(config.ManagedDirEnv, filepath.Join(dir, "managed"))
	t.Setenv(config.ManagedSystemEnv, "")
	root := config.New(dir)
	host := memory.New(root, nil, nil)
	if err := root.Load(); err != nil {
		t.Fatal(err)
	}
	host.Register(liveServices{})
	offered := &services{memory: &host.Registry, profiles: map[string]bool{}}
	if _, ok := any(offered).(tools.Absentee); !ok {
		t.Fatal("services is no tools.Absentee, so the tools host never asks it which names are absent")
	}
	cfg := root.In("default")
	for _, probe := range []struct {
		name       string
		sets, want bool
	}{{"vault_recall", false, true}, {"Vault_Recall", false, true}, {memory.Toolset, true, true}, {memory.Toolset, false, false},
		{"other", true, false}} {
		if got := offered.Absent(cfg, probe.name, probe.sets); got != probe.want {
			t.Errorf("Absent(%q, sets %t) before any session prepared = %t, want %t", probe.name, probe.sets, got, probe.want)
		}
	}
	if sets, unnamed := offered.Asleep(cfg); !slices.Equal(sets, []string{memory.Toolset}) || unnamed {
		t.Errorf("Asleep() before any session prepared = %v, %t, want [%s] and none unnamed", sets, unnamed, memory.Toolset)
	}
	if offered.Absent(root.In("other"), "vault_recall", false) {
		t.Error("Absent for a profile no extension offers the service to = true, want false")
	}
	offered.Prepare(&tools.Env{Config: cfg})
	if !slices.ContainsFunc(offered.Tools(), func(def tools.Def) bool { return def.Name == "vault_recall" }) {
		t.Fatal("Tools() after a session prepared does not list vault_recall")
	}
	if offered.Absent(cfg, "vault_recall", true) {
		t.Error("Absent(vault_recall) once listed = true, want false")
	}
	if sets, unnamed := offered.Asleep(cfg); len(sets) > 0 || unnamed {
		t.Errorf("Asleep() once listed = %v, %t, want nothing", sets, unnamed)
	}
}
