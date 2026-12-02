package dispatch

import (
	"fmt"
	"testing"

	"github.com/nickheyer/icebath/v2/internal/config"
	kanbanconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// Why a task of no profile waits names the default profile as the settings write it, ${NAME} and all, never the variable's value
func TestTheDefaultProfileIsNamedAsWritten(t *testing.T) {
	cfg := config.New(t.TempDir())
	cfg.Register(config.Sections{{Key: kanbanconfig.DispatchKey, Title: "Dispatch", Settings: []config.Setting{
		{Key: kanbanconfig.Enabled, Title: "Start tasks", Default: true},
		{Key: kanbanconfig.DefaultAssignee, Title: "Default profile", Default: ""},
		{Key: kanbanconfig.Profiles, Title: "Allowed profiles", Default: []string{}},
	}}})
	if err := cfg.Load(); err != nil {
		t.Fatal(err)
	}
	if err := cfg.Use("default"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	t.Setenv("ICEBATH_TEST_ASSIGNEE", "a-profile-never-said")
	if err := cfg.Set(kanbanconfig.DefaultAssignee, "${ICEBATH_TEST_ASSIGNEE}"); err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{config: cfg}
	if got, want := d.Presence(""), fmt.Sprintf(missingWait, "${ICEBATH_TEST_ASSIGNEE}"); got != want {
		t.Fatalf("a task of no profile waits as %q", got)
	}
	// A profile a task names is named as it is
	if got, want := d.Presence("elsewhere"), fmt.Sprintf(missingWait, "elsewhere"); got != want {
		t.Fatalf("a task of a profile waits as %q", got)
	}
}
