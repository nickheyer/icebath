package status

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/internal/status"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// The brief report lists a server start that the startup watchdog ended in a separate row, with the reason that the process recorded in
// a note under it and the time it ended. The processes that were killed or crashed stay under the unexpected exits, and an exit older
// than a week is left out
func TestAWatchdogExitIsListedWithItsReason(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Hour)
	stalled := logs.Exit{PID: 11, Purpose: running.AsServer, Version: "1.0.0", Started: started, Found: now, Code: launch.RestartExit,
		Reason: launch.StartupStalled, Exited: started.Add(5 * time.Minute)}
	crashed := logs.Exit{PID: 13, Purpose: running.AsWindow, Version: "1.0.0", Started: started, Found: now, Crashed: true}
	ended := logs.Exit{PID: 14, Purpose: running.AsCommand, Version: "1.0.0", Started: started, Found: now}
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
		t.Fatalf("the brief report gave %+v, want the logs section with two rows", sections)
	}
	at, found := started.Local().Format(time.DateTime), now.Local().Format(time.DateTime)
	unexpected, recorded := sections[0].Rows[0], sections[0].Rows[1]
	if unexpected.Label != "Unexpected exits" || unexpected.Value != strs.Count(2, "process")+" in the last week" ||
		unexpected.Mark != status.Warn {
		t.Errorf("the unexpected exits row is %q %q %v", unexpected.Label, unexpected.Value, unexpected.Mark)
	}
	wanted := []status.Row{
		{Label: "icebath terminal 1.0.0", Value: "started " + at + ", found gone " + found + " (crash details in crash.log)"},
		{Label: "icebath command 1.0.0", Value: "started " + at + ", found gone " + found},
	}
	if !slices.EqualFunc(unexpected.Rows, wanted, func(a, b status.Row) bool { return a.Label == b.Label && a.Value == b.Value }) {
		t.Errorf("the unexpected exits are %+v, want %+v", unexpected.Rows, wanted)
	}
	if recorded.Label != "Processes that ended themselves" || recorded.Value != "1 process in the last week" || recorded.Mark != status.Warn ||
		len(recorded.Notes) != 1 {
		t.Errorf("the row for processes that recorded their reason is %q %q %v %q", recorded.Label, recorded.Value, recorded.Mark,
			recorded.Notes)
	}
	if len(recorded.Rows) != 1 {
		t.Fatalf("the row for processes that recorded their reason lists %+v, want the stalled server start", recorded.Rows)
	}
	server := recorded.Rows[0]
	ending := started.Add(5 * time.Minute).Local().Format(time.DateTime)
	if server.Label != "icebath server 1.0.0" || server.Value != "started "+at+", ended itself "+ending ||
		!slices.Equal(server.Notes, []string{stalled.Why() + "."}) {
		t.Errorf("the stalled server start is %q %q %q, want the time it ended and the reason it recorded", server.Label, server.Value,
			server.Notes)
	}
}
