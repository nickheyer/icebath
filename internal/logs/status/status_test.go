package status

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/internal/status"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// TestAWatchdogExitIsListedWithItsReason verifies brief status separates recorded exits from unexpected kills/crashes and excludes exits
// older than one week.
func TestAWatchdogExitIsListedWithItsReason(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Hour)
	stalled := logs.Exit{PID: 11, Purpose: running.AsServer, Version: "1.0.0", Started: started, Found: now, Code: launch.RestartExit,
		Reason: launch.StartupStalled, Exited: started.Add(5 * time.Minute)}
	crashed := logs.Exit{PID: 13, Purpose: running.AsEmbedded, Version: "1.0.0", Started: started, Found: now, Crashed: true}
	ended := logs.Exit{PID: 14, Purpose: running.AsEmbedded, Version: "1.0.0", Started: started, Found: now}
	old := logs.Exit{PID: 15, Purpose: running.AsServer, Version: "1.0.0", Started: now.Add(-30 * 24 * time.Hour),
		Found: now.Add(-20 * 24 * time.Hour), Code: launch.RestartExit, Reason: launch.StartupStalled}
	cfg := config.New(t.TempDir())
	lg := logs.New(cfg)
	data, err := json.Marshal([]logs.Exit{stalled, crashed, ended, old})
	if err != nil {
		t.Fatal(err)
	}
	path := lg.Path("exits.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	sections := report{logs: lg}.Sections(t.Context(), status.Ask{Config: cfg, Depth: status.Brief})
	if len(sections) != 1 || sections[0].Name != status.Logs || len(sections[0].Rows) != 2 {
		t.Fatalf("Sections() brief = %+v, want Logs section with 2 rows", sections)
	}
	at, found := started.Local().Format(time.DateTime), now.Local().Format(time.DateTime)
	unexpected, recorded := sections[0].Rows[0], sections[0].Rows[1]
	if unexpected.Label != "Unexpected exits" || unexpected.Value != strs.Count(2, "process")+" in the last week" ||
		unexpected.Mark != status.Warn {
		t.Errorf("unexpected exits row = %q %q %v", unexpected.Label, unexpected.Value, unexpected.Mark)
	}
	wanted := []status.Row{
		{Label: "Program with an embedded icebath server 1.0.0", Value: "started " + at + ", found gone " + found +
			" (crash details in crash.log)"},
		{Label: "Program with an embedded icebath server 1.0.0", Value: "started " + at + ", found gone " + found},
	}
	if !slices.EqualFunc(unexpected.Rows, wanted, func(a, b status.Row) bool { return a.Label == b.Label && a.Value == b.Value }) {
		t.Errorf("unexpected exits = %+v, want %+v", unexpected.Rows, wanted)
	}
	if recorded.Label != "Recorded exits" || recorded.Value != "1 process in the last week" || recorded.Mark != status.Warn ||
		len(recorded.Notes) != 1 {
		t.Errorf("recorded exits row = %q %q %v %q", recorded.Label, recorded.Value, recorded.Mark,
			recorded.Notes)
	}
	if len(recorded.Rows) != 1 {
		t.Fatalf("recorded exits rows = %+v, want stalled server start", recorded.Rows)
	}
	server := recorded.Rows[0]
	ending := started.Add(5 * time.Minute).Local().Format(time.DateTime)
	if server.Label != "icebath server 1.0.0" || server.Value != "started "+at+", exited "+ending ||
		!slices.Equal(server.Notes, []string{stalled.Why() + "."}) {
		t.Errorf("stalled server row = %q %q %q, want exit time and recorded reason", server.Label, server.Value,
			server.Notes)
	}
}
