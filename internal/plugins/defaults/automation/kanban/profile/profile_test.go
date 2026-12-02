package profile

import (
	"reflect"
	"testing"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// A renamed profile takes its place in the settings of the board as they are written: a name a variable gives keeps its reference, and
// the other names of the list keep theirs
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
		t.Fatalf("the default profile is written as %v", got)
	}
	if got := cfg.Written(kanbanconfig.Planner); got != "job" {
		t.Fatalf("the planner is written as %v", got)
	}
	want := []string{"${ICEBATH_TEST_ASSIGNEE}", "job", "home"}
	if got := cast.ToStringSlice(cfg.Written(kanbanconfig.Profiles)); !reflect.DeepEqual(got, want) {
		t.Fatalf("the allowed profiles are written as %v", got)
	}
}
