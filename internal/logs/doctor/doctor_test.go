package doctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/doctor"
	"github.com/nickheyer/icebath/v2/internal/launch"
	"github.com/nickheyer/icebath/v2/internal/logs"
	"github.com/nickheyer/icebath/v2/internal/running"
)

// exited writes the processes to exits.json in a temporary settings folder, in the same shape that the logs host keeps, and returns a
// logs host for that folder
func exited(t *testing.T, exits ...logs.Exit) *logs.Logs {
	t.Helper()
	lg := logs.New(config.New(t.TempDir()))
	data, err := json.Marshal(exits)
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
	return lg
}

// The doctor reports a server start that the startup watchdog ended with the reason that the process recorded, in a separate finding. A
// process that recorded another reason gets a separate note. Neither one counts with the crashes or with the processes that were killed
// or lost power, and an exit older than a week is left out
func TestAWatchdogExitIsReportedWithItsReason(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Hour)
	stalled := logs.Exit{PID: 11, Purpose: running.AsServer, Version: "1.0.0", Started: started, Found: now, Code: launch.RestartExit,
		Reason: launch.StartupStalled, Exited: started.Add(5 * time.Minute)}
	stopped := logs.Exit{PID: 12, Purpose: running.AsServer, Version: "1.0.0", Started: started, Found: now, Code: 3,
		Reason: "test_reason", Exited: started.Add(time.Minute)}
	crashed := logs.Exit{PID: 13, Purpose: running.AsWindow, Version: "1.0.0", Started: started, Found: now, Crashed: true}
	ended := logs.Exit{PID: 14, Purpose: running.AsCommand, Version: "1.0.0", Started: started, Found: now}
	old := logs.Exit{PID: 15, Purpose: running.AsServer, Version: "1.0.0", Started: now.Add(-30 * 24 * time.Hour),
		Found: now.Add(-20 * 24 * time.Hour), Code: launch.RestartExit, Reason: launch.StartupStalled}
	findings, err := checks{logs: exited(t, stalled, stopped, crashed, ended, old)}.exits(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	at := started.Local().Format(time.DateTime)
	want := []doctor.Finding{
		{Status: doctor.Warn, Text: "icebath crashed once in the last week", Detail: "icebath terminal 1.0.0 that started " + at, Key: "crashed"},
		{Status: doctor.Warn, Text: "The startup watchdog ended a stalled server start once in the last week",
			Detail: "icebath server 1.0.0 that started " + at + ". " + stalled.Why(), Key: "stalled"},
		{Status: doctor.Note, Text: "icebath ended itself once in the last week",
			Detail: "icebath server 1.0.0 that started " + at + ". " + stopped.Why(), Key: "stopped"},
		{Status: doctor.Note, Text: "icebath ended without stopping once in the last week", Detail: "icebath command 1.0.0 that started " + at,
			Key: "ended"},
	}
	if len(findings) != len(want) {
		t.Fatalf("the doctor gave %d findings, want %d: %+v", len(findings), len(want), findings)
	}
	for i, finding := range findings {
		if finding.Status != want[i].Status || finding.Text != want[i].Text || finding.Detail != want[i].Detail || finding.Key != want[i].Key {
			t.Errorf("finding %d is %v %q %q %q, want %v %q %q %q", i, finding.Status, finding.Text, finding.Detail, finding.Key,
				want[i].Status, want[i].Text, want[i].Detail, want[i].Key)
		}
		if finding.Fix == "" {
			t.Errorf("the finding %q has no fix", finding.Key)
		}
	}
	// The reason that the watchdog recorded reaches the user: its exit code and the file with the goroutine stacks
	for _, word := range []string{"exit code 75", "startup-watchdog.log"} {
		if !strings.Contains(findings[1].Detail, word) {
			t.Errorf("the startup watchdog finding %q does not say %q", findings[1].Detail, word)
		}
	}
	if !strings.Contains(findings[1].Fix, "Startup timeout") {
		t.Errorf("the startup watchdog finding does not point to the Startup timeout setting: %q", findings[1].Fix)
	}
	if !strings.Contains(findings[2].Detail, "exit code 3") || !strings.Contains(findings[2].Detail, "test_reason") {
		t.Errorf("the finding for another recorded reason does not give the code and the reason: %q", findings[2].Detail)
	}
	for _, finding := range slices.Concat(findings[:1], findings[3:]) {
		if strings.Contains(finding.Detail, "watchdog") || strings.Contains(finding.Detail, "itself") {
			t.Errorf("the finding %q counts a process that recorded its reason: %q", finding.Key, finding.Detail)
		}
	}
}

// With only an exit older than a week, the doctor finds every process well
func TestAnOldWatchdogExitIsLeftOut(t *testing.T) {
	now := time.Now()
	old := logs.Exit{PID: 15, Purpose: running.AsServer, Version: "1.0.0", Started: now.Add(-30 * 24 * time.Hour),
		Found: now.Add(-20 * 24 * time.Hour), Code: launch.RestartExit, Reason: launch.StartupStalled}
	findings, err := checks{logs: exited(t, old)}.exits(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Status != doctor.Good {
		t.Errorf("an exit older than a week gave %+v, want one good finding", findings)
	}
}
