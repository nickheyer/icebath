package cards

import (
	"errors"
	"runtime"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/term/emu"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

func testTerminalEnv(t *testing.T) *Env {
	t.Helper()
	dir := t.TempDir()
	return &Env{
		Theme:   theme.Plain(),
		Keys:    keys.Default(),
		Ctx:     t.Context(),
		Root:    dir,
		WorkDir: func() string { return dir },
	}
}

func openIdleSession(t *testing.T) *emu.Session {
	t.Helper()
	cmd := term.Command{Path: "/bin/sh", Args: []string{"-c", "sleep 30"}}
	if runtime.GOOS == "windows" {
		cmd = term.Command{Path: "cmd.exe", Args: []string{"/c", "ping -n 30 127.0.0.1 >nul"}}
	}
	sess, err := emu.Open(cmd, 80, 24, emu.Options{})
	if err != nil {
		t.Skipf("unable to open PTY session: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func TestClosingTerminalWhileStartingEndsOnceAndReapsSession(t *testing.T) {
	t.Run("ClosedMsg while starting", func(t *testing.T) {
		termCard := NewTerminal(testTerminalEnv(t), 1, "")
		var ends []TerminalEnd
		termCard.OnEnd = func(e TerminalEnd) tea.Cmd {
			ends = append(ends, e)
			return nil
		}
		termCard.starting = true

		termCard.Update(wm.ClosedMsg{})
		if len(ends) != 1 || !ends[0].Closed {
			t.Fatalf("ends after ClosedMsg = %+v, want 1 entry with Closed=true", ends)
		}

		sess := openIdleSession(t)
		_, cmd := termCard.Update(termStartMsg{t: termCard, s: sess, cols: 80, rows: 24})
		if cmd != nil {
			t.Fatalf("expected nil command when closed terminal receives termStartMsg, got non-nil")
		}
		if len(ends) != 1 {
			t.Fatalf("OnEnd ran %d times after late termStartMsg, want 1", len(ends))
		}
		select {
		case <-sess.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("late session was not closed after terminal closed while starting")
		}
	})

	t.Run("EndedMsg while starting", func(t *testing.T) {
		termCard := NewTerminal(testTerminalEnv(t), 2, "")
		var ends []TerminalEnd
		termCard.OnEnd = func(e TerminalEnd) tea.Cmd {
			ends = append(ends, e)
			return nil
		}
		termCard.starting = true

		termCard.Update(wm.EndedMsg{})
		if len(ends) != 1 || !ends[0].Closed {
			t.Fatalf("ends after EndedMsg = %+v, want 1 entry with Closed=true", ends)
		}

		sess := openIdleSession(t)
		termCard.Update(termStartMsg{t: termCard, s: sess, cols: 80, rows: 24})
		if len(ends) != 1 {
			t.Fatalf("OnEnd ran %d times after late termStartMsg, want 1", len(ends))
		}
		select {
		case <-sess.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("late session was not closed after EndedMsg while starting")
		}
	})

	t.Run("start error after close does not notify or re-report", func(t *testing.T) {
		termCard := NewTerminal(testTerminalEnv(t), 3, "")
		var ends []TerminalEnd
		termCard.OnEnd = func(e TerminalEnd) tea.Cmd {
			ends = append(ends, e)
			return nil
		}
		termCard.starting = true

		termCard.Update(wm.ClosedMsg{})
		if len(ends) != 1 {
			t.Fatalf("ends after ClosedMsg = %d, want 1", len(ends))
		}

		_, cmd := termCard.Update(termStartMsg{t: termCard, err: errors.New("spawn failed")})
		if len(ends) != 1 {
			t.Fatalf("OnEnd ran %d times after start error, want 1", len(ends))
		}
		if cmd != nil {
			t.Fatal("expected nil command (no notice) on start error after close")
		}
	})
}

func TestTerminalEndedMsgClosesAsClosedMsgDoes(t *testing.T) {
	termCard := NewTerminalArgv(testTerminalEnv(t), 1, "", []string{"echo", "hi"})
	var ends []TerminalEnd
	termCard.OnEnd = func(e TerminalEnd) tea.Cmd {
		ends = append(ends, e)
		return nil
	}

	termCard.Update(wm.EndedMsg{})
	if len(ends) != 1 || !ends[0].Closed {
		t.Fatalf("first EndedMsg produced %+v, want 1 entry with Closed=true", ends)
	}
	termCard.Update(wm.EndedMsg{})
	if len(ends) != 1 {
		t.Fatalf("second EndedMsg ran OnEnd again (count=%d)", len(ends))
	}
}

func TestAdoptEndsTheWaitsOfTheWindowBefore(t *testing.T) {
	termCard := NewTerminal(testTerminalEnv(t), 1, "")
	sess := openIdleSession(t)
	termCard.started(termStartMsg{t: termCard, s: sess, cols: 80, rows: 24})

	waitCmd := termCard.wait(sess, time.Time{})
	finCmd := termCard.finish(sess)
	waitCh := make(chan tea.Msg, 1)
	finCh := make(chan tea.Msg, 1)
	go func() { waitCh <- waitCmd() }()
	go func() { finCh <- finCmd() }()

	newEnv := testTerminalEnv(t)
	termCard.Adopt(newEnv)

	select {
	case msg := <-waitCh:
		if msg != nil {
			t.Fatalf("wait returned %T after Adopt, want nil", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not return after Adopt")
	}
	select {
	case msg := <-finCh:
		if msg != nil {
			t.Fatalf("finish returned %T after Adopt, want nil", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("finish did not return after Adopt")
	}

	initCmd := termCard.Init()
	if initCmd == nil {
		t.Fatal("Init after Adopt returned nil command")
	}
	if termCard.sess != sess {
		t.Fatal("Init after Adopt replaced the live session")
	}
	if termCard.starting {
		t.Fatal("Init after Adopt started a second session")
	}
}

func TestCarriesOnlyALiveInteractiveShell(t *testing.T) {
	interactive := NewTerminal(testTerminalEnv(t), 1, "")
	if interactive.Carries() {
		t.Fatal("unstarted interactive terminal should not carry")
	}
	sess1 := openIdleSession(t)
	interactive.started(termStartMsg{t: interactive, s: sess1, cols: 80, rows: 24})
	if !interactive.Carries() {
		t.Fatal("live interactive terminal should carry")
	}
	interactive.Update(wm.ClosedMsg{})
	if interactive.Carries() {
		t.Fatal("closed interactive terminal should not carry")
	}

	oneOff := NewTerminalCommand(testTerminalEnv(t), 2, "", "echo hi")
	sess2 := openIdleSession(t)
	oneOff.started(termStartMsg{t: oneOff, s: sess2, cols: 80, rows: 24})
	if oneOff.Carries() {
		t.Fatal("NewTerminalCommand with live session should not carry")
	}

	direct := NewTerminalArgv(testTerminalEnv(t), 3, "", []string{"echo", "hi"})
	sess3 := openIdleSession(t)
	direct.started(termStartMsg{t: direct, s: sess3, cols: 80, rows: 24})
	if direct.Carries() {
		t.Fatal("NewTerminalArgv with live session should not carry")
	}
}

type lazySearchSource struct {
	lines []string
	reads int
}

func (s *lazySearchSource) Title() string                     { return "lazy" }
func (s *lazySearchSource) Init() tea.Cmd                     { return nil }
func (s *lazySearchSource) Update(tea.Msg) (wm.Card, tea.Cmd) { return s, nil }
func (s *lazySearchSource) View(int, int) string              { return "" }
func (s *lazySearchSource) ReadRows() int                     { return len(s.lines) }
func (s *lazySearchSource) ReadRow(i int) string              { return s.lines[i] }
func (s *lazySearchSource) ReadWindow() (int, int)            { return 0, len(s.lines) }
func (s *lazySearchSource) ReadScroll(int)                    {}
func (s *lazySearchSource) ReadPrompt(int, int) (int, bool)   { return 0, false }
func (s *lazySearchSource) ReadBlock(row int) (int, int)      { return row, row + 1 }
func (s *lazySearchSource) ReadAll() func() []string {
	return func() []string {
		s.reads++
		return s.lines
	}
}

func TestReaderFindDefersSnapshotUntilCommandRuns(t *testing.T) {
	src := &lazySearchSource{lines: []string{"alpha", "needle here", "omega"}}
	r := NewReader(src, keys.Default())
	r.query = "needle"

	cmd := r.find()
	if cmd == nil {
		t.Fatal("find returned nil command for Searchable source")
	}
	if src.reads != 0 {
		t.Fatalf("snapshot ran %d times on UI loop, want 0", src.reads)
	}

	msg, ok := cmd().(ReaderFound)
	if !ok {
		t.Fatalf("command returned %T, want ReaderFound", msg)
	}
	if src.reads != 1 {
		t.Fatalf("snapshot ran %d times after command execution, want 1", src.reads)
	}
	r.Found(msg)
	if len(r.hits) != 1 || r.hits[0].row != 1 {
		t.Fatalf("hits = %+v, want 1 hit on row 1", r.hits)
	}
}
