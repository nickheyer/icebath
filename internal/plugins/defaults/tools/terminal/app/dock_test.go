package app

import (
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	terminalv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/terminal/v1"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
)

func TestDockHeaderStylesSemanticallyByProcessStatus(t *testing.T) {
	look := theme.Blackwall()
	now := time.Date(2026, 12, 6, 13, 28, 0, 0, time.UTC)

	t.Run("ended cleanly uses dim mark and neutral heading instead of red accent", func(t *testing.T) {
		p := listedAt([]*terminalv1.Process{
			{Id: "p1", Command: "make test", Status: "exited", HasExitCode: true, ExitCode: 0, SinceExitSeconds: 120},
		}, now)
		head, items := p.Rows(80, now, look, false)
		if len(head) != 1 || len(items) != 1 {
			t.Fatalf("unexpected row counts: head=%d items=%d", len(head), len(items))
		}
		if got := ansi.Strip(head[0]); got != look.Glyphs.Down+" Background processes: 1 ended" {
			t.Errorf("plain head = %q", got)
		}
		if !strings.HasPrefix(head[0], render.Dim(look.Glyphs.Down, look)) {
			t.Errorf("expected dim disclosure mark, got %q", head[0])
		}
		redAccent := lipgloss.NewStyle().Foreground(look.Accent).Bold(true).Render("Background processes: 1 ended")
		if strings.Contains(head[0], redAccent) {
			t.Errorf("succeeded ended process should not use red accent header: %q", head[0])
		}
		if !strings.Contains(head[0], render.Heading("Background processes", look)) {
			t.Errorf("expected neutral heading for clean ended process: %q", head[0])
		}
	})

	t.Run("running process uses cool style matching other live docks", func(t *testing.T) {
		p := listedAt([]*terminalv1.Process{
			{Id: "p1", Command: "go test ./...", Status: "running", UptimeSeconds: 15},
		}, now)
		head, _ := p.Rows(80, now, look, false)
		if len(head) != 1 {
			t.Fatalf("expected 1 head row, got %d", len(head))
		}
		if !strings.HasPrefix(head[0], render.Cool(look.Glyphs.Down, look)) {
			t.Errorf("expected cool disclosure mark for running process, got %q", head[0])
		}
		if !strings.Contains(head[0], render.Cool("Background processes: 1 running", look)) {
			t.Errorf("expected cool header for running process, got %q", head[0])
		}
	})

	t.Run("failed ended process uses alarm style", func(t *testing.T) {
		p := listedAt([]*terminalv1.Process{
			{Id: "p1", Command: "make test", Status: "exited", HasExitCode: true, ExitCode: 1, SinceExitSeconds: 60},
		}, now)
		head, _ := p.Rows(80, now, look, false)
		if len(head) != 1 {
			t.Fatalf("expected 1 head row, got %d", len(head))
		}
		if !strings.HasPrefix(head[0], render.Bad(look.Glyphs.Down, look)) {
			t.Errorf("expected alarm disclosure mark for failed process, got %q", head[0])
		}
		wantAlarm := lipgloss.NewStyle().Foreground(look.Alarm).Bold(true).Render("Background processes: 1 ended")
		if !strings.Contains(head[0], wantAlarm) {
			t.Errorf("expected alarm header for failed process, got %q", head[0])
		}
	})
}

func TestSeenWithPrunesEndedProcessesByTTL(t *testing.T) {
	kept := &seen{ended: map[string]endedProcess{}}
	t0 := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	sessions := []string{"s1"}

	clean := &terminalv1.Process{Id: "clean", SessionId: "s1", Command: "make test", Status: "exited", HasExitCode: true, ExitCode: 0, SinceExitSeconds: 10}
	fail := &terminalv1.Process{Id: "fail", SessionId: "s1", Command: "go vet", Status: "exited", HasExitCode: true, ExitCode: 1, SinceExitSeconds: 10}
	run := &terminalv1.Process{Id: "run", SessionId: "s1", Command: "npm run dev", Status: "running", UptimeSeconds: 5}

	got := kept.with(sessions, []*terminalv1.Process{clean, fail, run}, t0)
	if len(got) != 3 {
		t.Fatalf("initial with() len = %d, want 3", len(got))
	}

	// After 60s (> endedCleanTTL, < endedFailTTL), server stops listing ended processes: clean is pruned, fail and running stay.
	t1 := t0.Add(60 * time.Second)
	got = kept.with(sessions, []*terminalv1.Process{run}, t1)
	if len(got) != 2 {
		t.Fatalf("after 60s len = %d, want 2 (running + failed)", len(got))
	}
	if _, ok := kept.ended["clean"]; ok {
		t.Errorf("expected cleanly ended process to be pruned after TTL")
	}

	// After 6m (> endedFailTTL), failed process is also pruned.
	t2 := t0.Add(6 * time.Minute)
	got = kept.with(sessions, []*terminalv1.Process{run}, t2)
	if len(got) != 1 || got[0].GetId() != "run" {
		t.Fatalf("after 6m got = %v, want only running process", got)
	}
}

// TestTerminalLeaderKeysOpenAWindowOrATab verifies the leader chords that open a terminal in this space and in a new tab, and that a
// title and its details sit one table column gap apart.
func TestTerminalLeaderKeysOpenAWindowOrATab(t *testing.T) {
	leading := leaderKeys()
	if len(leading) != 2 {
		t.Fatalf("got %d leader actions, want 2", len(leading))
	}
	for i, want := range []struct{ id, chord string }{{keys.LeaderID + ".open.terminal", "t"}, {keys.LeaderID + ".open.terminal.tab", "T"}} {
		if a := leading[i]; a.ID != want.id || a.Context != keys.Leader || a.Group != "session" || !slices.Equal(a.Default, []string{want.chord}) {
			t.Errorf("leader action %d = %+v, want %s on %q", i, a, want.id, want.chord)
		}
	}
	if gap := apart(); gap != strings.Repeat(" ", render.ColumnGap) {
		t.Errorf("apart() = %q, want %d spaces", gap, render.ColumnGap)
	}
}
