package doctor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/doctor"
	"github.com/lotekrelay/icebath/v2/internal/launch"
	launchconfig "github.com/lotekrelay/icebath/v2/internal/launch/config"
	"github.com/lotekrelay/icebath/v2/internal/logs"
	"github.com/lotekrelay/icebath/v2/internal/running"
)

// exited writes exits to exits.json in a temporary config directory and returns a Logs instance for it.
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

// TestAWatchdogExitIsReportedWithItsReason verifies startup watchdog and recorded exits appear in distinct findings separate from crashes
// and unexpected kills, and excludes exits older than one week.
func TestAWatchdogExitIsReportedWithItsReason(t *testing.T) {
	now := time.Now()
	started := now.Add(-time.Hour)
	stalled := logs.Exit{PID: 11, Purpose: running.AsServer, Version: "1.0.0", Started: started, Found: now, Code: launch.RestartExit,
		Reason: launch.StartupStalled, Exited: started.Add(5 * time.Minute)}
	stopped := logs.Exit{PID: 12, Purpose: running.AsServer, Version: "1.0.0", Started: started, Found: now, Code: 3,
		Reason: "test_reason", Exited: started.Add(time.Minute)}
	crashed := logs.Exit{PID: 13, Purpose: running.AsEmbedded, Version: "1.0.0", Started: started, Found: now, Crashed: true}
	ended := logs.Exit{PID: 14, Purpose: running.AsEmbedded, Version: "1.0.0", Started: started, Found: now}
	old := logs.Exit{PID: 15, Purpose: running.AsServer, Version: "1.0.0", Started: now.Add(-30 * 24 * time.Hour),
		Found: now.Add(-20 * 24 * time.Hour), Code: launch.RestartExit, Reason: launch.StartupStalled}
	findings, err := checks{logs: exited(t, stalled, stopped, crashed, ended, old)}.exits(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	at := started.Local().Format(time.DateTime)
	want := []doctor.Finding{
		{Status: doctor.Warn, Text: "icebath crashed once in the last week",
			Detail: "Program with an embedded icebath server 1.0.0 started " + at, Key: "crashed"},
		{Status: doctor.Warn, Text: "Startup watchdog ended a stalled server start once in the last week",
			Detail: "icebath server 1.0.0 started " + at + ". " + stalled.Why(), Key: "stalled"},
		{Status: doctor.Note, Text: "icebath exited with a recorded reason once in the last week",
			Detail: "icebath server 1.0.0 started " + at + ". " + stopped.Why(), Key: "stopped"},
		{Status: doctor.Note, Text: "icebath exited unexpectedly once in the last week",
			Detail: "Program with an embedded icebath server 1.0.0 started " + at, Key: "ended"},
	}
	if len(findings) != len(want) {
		t.Fatalf("exits() returned %d findings, want %d: %+v", len(findings), len(want), findings)
	}
	for i, finding := range findings {
		if finding.Status != want[i].Status || finding.Text != want[i].Text || finding.Detail != want[i].Detail || finding.Key != want[i].Key {
			t.Errorf("finding %d = %v %q %q %q, want %v %q %q %q", i, finding.Status, finding.Text, finding.Detail, finding.Key,
				want[i].Status, want[i].Text, want[i].Detail, want[i].Key)
		}
		if finding.Fix == "" {
			t.Errorf("finding %q missing Fix", finding.Key)
		}
	}
	// Verify watchdog details include exit code and stack dump file.
	for _, word := range []string{"exit code 75", "startup-watchdog.log"} {
		if !strings.Contains(findings[1].Detail, word) {
			t.Errorf("watchdog finding detail %q missing %q", findings[1].Detail, word)
		}
	}
	if !strings.Contains(findings[1].Fix, "/settings "+launchconfig.StartupTimeout) {
		t.Errorf("watchdog finding fix %q does not name the startup timeout setting", findings[1].Fix)
	}
	if !strings.Contains(findings[2].Detail, "Exited with code 3") || !strings.Contains(findings[2].Detail, "test_reason") {
		t.Errorf("recorded exit detail %q missing code or reason", findings[2].Detail)
	}
	for _, finding := range slices.Concat(findings[:1], findings[3:]) {
		if strings.Contains(finding.Detail, "watchdog") || strings.Contains(finding.Detail, "Exited with code") {
			t.Errorf("finding %q unexpectedly includes recorded exit details: %q", finding.Key, finding.Detail)
		}
	}
}

// TestAnOldWatchdogExitIsLeftOut verifies exits older than one week result in a healthy status.
func TestAnOldWatchdogExitIsLeftOut(t *testing.T) {
	now := time.Now()
	old := logs.Exit{PID: 15, Purpose: running.AsServer, Version: "1.0.0", Started: now.Add(-30 * 24 * time.Hour),
		Found: now.Add(-20 * 24 * time.Hour), Code: launch.RestartExit, Reason: launch.StartupStalled}
	findings, err := checks{logs: exited(t, old)}.exits(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || findings[0].Status != doctor.Good {
		t.Errorf("exits() with old entry = %+v, want single Good finding", findings)
	}
}
