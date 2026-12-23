package profile

import (
	"reflect"
	"testing"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// Verify settle replaces literal profile names on rename while preserving env-var references like ${NAME}.
func TestARenameKeepsReferences(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: kanbanconfig.DispatchKey, Title: "Dispatch", Settings: []config.Setting{
		{Key: kanbanconfig.DefaultAssignee, Title: "Default profile", Default: ""},
		{Key: kanbanconfig.Planner, Title: "Planner profile", Default: ""},
		{Key: kanbanconfig.Profiles, Title: "Allowed profiles", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_ASSIGNEE", "work")
	for key, value := range map[string]any{kanbanconfig.DefaultAssignee: "${ICEBATH_TEST_ASSIGNEE}", kanbanconfig.Planner: "work",
		kanbanconfig.Profiles: []string{"${ICEBATH_TEST_ASSIGNEE}", "work", "home"}} {
		if err := cfg.Set(key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := settle(cfg, "work", "job"); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Written(kanbanconfig.DefaultAssignee); got != "${ICEBATH_TEST_ASSIGNEE}" {
		t.Fatalf("DefaultAssignee = %v, want ${ICEBATH_TEST_ASSIGNEE}", got)
	}
	if got := cfg.Written(kanbanconfig.Planner); got != "job" {
		t.Fatalf("Planner = %v, want job", got)
	}
	want := []string{"${ICEBATH_TEST_ASSIGNEE}", "job", "home"}
	if got := cast.ToStringSlice(cfg.Written(kanbanconfig.Profiles)); !reflect.DeepEqual(got, want) {
		t.Fatalf("Profiles = %v, want %v", got, want)
	}
}
