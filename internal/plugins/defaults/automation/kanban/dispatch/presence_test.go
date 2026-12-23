package dispatch

import (
	"fmt"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/config"
	kanbanconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/automation/kanban/config"
)

// Verify Presence formats an unassigned task's wait message using the raw DefaultAssignee config string rather than its expanded env value.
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
	t.Setenv("ICEBATH_TEST_ASSIGNEE", "unreferenced-profile")
	if err := cfg.Set(kanbanconfig.DefaultAssignee, "${ICEBATH_TEST_ASSIGNEE}"); err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{config: cfg}
	if got, want := d.Presence(""), fmt.Sprintf(missingWait, "${ICEBATH_TEST_ASSIGNEE}"); got != want {
		t.Fatalf("Presence(\"\") = %q, want %q", got, want)
	}
	// Explicit assignee names are formatted verbatim.
	if got, want := d.Presence("elsewhere"), fmt.Sprintf(missingWait, "elsewhere"); got != want {
		t.Fatalf("Presence(\"elsewhere\") = %q, want %q", got, want)
	}
}
