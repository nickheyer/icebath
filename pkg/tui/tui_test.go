package tui

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// drain executes cmd and any nested applyMsg commands, collecting SettingChangedMsg values.
func drain(cmd tea.Cmd) []cards.SettingChangedMsg {
	if cmd == nil {
		return nil
	}
	var told []cards.SettingChangedMsg
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, each := range msg {
			told = append(told, drain(each)...)
		}
	case applyMsg:
		told = append(told, drain(msg())...)
	case cards.SettingChangedMsg:
		told = append(told, msg)
	}
	return told
}

// TestChangedTellsTheValueInUse verifies that display-only values (e.g. ${VAR}) trigger a background read before notifying followers.
func TestChangedTellsTheValueInUse(t *testing.T) {
	var heard []string
	screens := []Screen{{ID: "follower", Follows: map[string]func(*Kit, string) tea.Cmd{
		"terminal.shell": func(_ *Kit, value string) tea.Cmd {
			heard = append(heard, value)
			return nil
		},
	}}}
	reads := 0
	failing := false
	k := &Kit{shared: &shared{screens: screens, settings: map[string]string{}, values: map[string]string{},
		read: func(key string) (string, error) {
			reads++
			if failing {
				return "", errors.New("unreachable")
			}
			return `"/bin/zsh"`, nil
		},
		shown: func(value string) bool { return strings.Contains(value, "${") }}}
	told := drain(k.Changed("terminal.shell", `"/bin/bash"`))
	if reads != 0 || !slices.Equal(heard, []string{`"/bin/bash"`}) || len(told) != 1 || told[0].Value != `"/bin/bash"` {
		t.Fatalf("literal value: reads = %d, heard = %v, told = %v", reads, heard, told)
	}
	told = drain(k.Changed("terminal.shell", `"${SHELL}"`))
	if reads != 1 || !slices.Equal(heard, []string{`"/bin/bash"`, `"/bin/zsh"`}) || len(told) != 1 || told[0].Value != `"/bin/zsh"` {
		t.Fatalf("variable value: reads = %d, heard = %v, told = %v", reads, heard, told)
	}
	if k.values["terminal.shell"] != `"/bin/zsh"` {
		t.Fatalf("cached value = %q, want %q", k.values["terminal.shell"], `"/bin/zsh"`)
	}
	// Unreadable values must not notify followers or cards, nor emit the raw reference.
	failing = true
	told = drain(k.Changed("terminal.shell", `"${OTHER}"`))
	if len(told) != 0 || len(heard) != 2 || k.values["terminal.shell"] != `"/bin/zsh"` {
		t.Fatalf("unreadable value still notified: heard = %v, told = %v", heard, told)
	}
	// A kit without a read callback forwards all values directly.
	bare := &Kit{shared: &shared{screens: screens, settings: map[string]string{}, values: map[string]string{}}}
	if told := drain(bare.Changed("terminal.shell", `"${SHELL}"`)); len(told) != 1 || heard[len(heard)-1] != `"${SHELL}"` {
		t.Fatalf("kit without read fn: heard = %v, told = %v", heard, told)
	}
}

// counted is a test card that counts View calls.
type counted struct {
	name  string
	drawn int
}

func (c *counted) Title() string                     { return c.name }
func (c *counted) Init() tea.Cmd                     { return nil }
func (c *counted) Update(tea.Msg) (wm.Card, tea.Cmd) { return c, nil }
func (c *counted) View(int, int) string {
	c.drawn++
	return c.name
}

// TestRereadDrawsItsCardOnlyWhenItChangedSomething verifies Reread skips redraws when unchanged and redraws only the target card on change.
func TestRereadDrawsItsCardOnlyWhenItChangedSomething(t *testing.T) {
	m := &model{kit: &Kit{WM: wm.New()}}
	m.kit.WM.SetSize(80, 24)
	space, _ := m.kit.WM.AddWorkspace("1")
	one, other := &counted{name: "one"}, &counted{name: "other"}
	m.kit.WM.Open(space, one)
	m.kit.WM.Open(space, other)
	// Advance 240 frames so opening animations settle.
	for range 240 {
		m.kit.WM.Advance(1.0 / 60)
		m.kit.WM.Redraw()
		m.View()
	}
	held := "as read"
	read := func(found string) tea.Msg {
		return Reread(one, func() func() bool {
			return func() bool {
				if held == found {
					return false
				}
				held = found
				return true
			}
		})()
	}
	before := [2]int{one.drawn, other.drawn}
	if _, cmd := m.Update(read("as read")); cmd != nil {
		t.Error("unchanged Reread returned a non-nil command")
	}
	m.View()
	if now := [2]int{one.drawn, other.drawn}; now != before {
		t.Errorf("unchanged Reread redrew cards %v times, want [0 0]", [2]int{now[0] - before[0], now[1] - before[1]})
	}
	m.Update(read("read again"))
	m.View()
	if now := [2]int{one.drawn - before[0], other.drawn - before[1]}; now != [2]int{1, 0} {
		t.Errorf("changed Reread redrew cards %v times, want [1 0]", now)
	}
	if msg := Reread(one, func() func() bool { return nil })(); msg != nil {
		t.Errorf("nil check Reread returned %T, want nil", msg)
	}
}

// TestApplyBeforeRunQueuesUntilAttached verifies that a setting follower calling Kit.Apply during New neither panics nor drops the work,
// and replays it once a program sender attaches.
func TestApplyBeforeRunQueuesUntilAttached(t *testing.T) {
	ran := 0
	screens := []Screen{{ID: "early", Follows: map[string]func(*Kit, string) tea.Cmd{
		"profile.active": func(kit *Kit, _ string) tea.Cmd {
			kit.Apply(func() tea.Cmd {
				ran++
				return nil
			})
			return nil
		},
	}}}
	w, err := New(t.Context(), screens, Options{Settings: map[string]string{"profile.active": `"default"`}})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	if ran != 0 {
		t.Fatalf("Apply ran %d times before attach, want 0", ran)
	}
	sent := make(chan tea.Msg, 2)
	stop := w.model.outbox.attach(func(msg tea.Msg) { sent <- msg })
	defer stop()
	drain(func() tea.Msg { return <-sent })
	if ran != 1 {
		t.Fatalf("queued Apply ran %d times after attach, want 1", ran)
	}
	w.model.kit.Apply(func() tea.Cmd {
		ran += 10
		return nil
	})
	drain(func() tea.Msg { return <-sent })
	if ran != 11 {
		t.Fatalf("post-attach Apply ran = %d, want 11", ran)
	}
}

type endedRecorder struct {
	key   string
	ended int
}

func (r *endedRecorder) Key() string   { return r.key }
func (r *endedRecorder) Title() string { return r.key }
func (r *endedRecorder) Init() tea.Cmd { return nil }
func (r *endedRecorder) View(int, int) string {
	return r.key
}

func (r *endedRecorder) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	if _, ok := msg.(wm.EndedMsg); ok {
		r.ended++
	}
	return r, nil
}

func TestModelFinishSemantics(t *testing.T) {
	ttyErr := errors.New("terminal closed")
	newTestModel := func(ended bool, kept *wm.Layout) *model {
		m := &model{
			ended: ended,
			kept:  kept,
			kit:   &Kit{WM: wm.New()},
		}
		m.kit.WM.SetSize(80, 24)
		ws, _ := m.kit.WM.AddWorkspace("1")
		m.kit.WM.Open(ws, &endedRecorder{key: "pane-1"})
		return m
	}

	t.Run("ended with canceled context saves layout and returns nil", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(errors.New("stop"))
		m := newTestModel(true, nil)
		var kept []wm.Layout
		if err := m.finish(ctx, nil, func(l wm.Layout) { kept = append(kept, l) }); err != nil {
			t.Fatalf("finish() = %v, want nil", err)
		}
		if len(kept) != 1 || len(kept[0].Workspaces) != 1 || len(kept[0].Workspaces[0].Tiles) != 1 || kept[0].Workspaces[0].Tiles[0].Key != "pane-1" {
			t.Fatalf("keep received %+v, want 1 layout with pane-1", kept)
		}
	})

	t.Run("ended with canceled context and terminal error saves layout and returns nil", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		cancel(errors.New("stop"))
		m := newTestModel(true, nil)
		kept := 0
		if err := m.finish(ctx, ttyErr, func(wm.Layout) { kept++ }); err != nil {
			t.Fatalf("finish() = %v, want nil", err)
		}
		if kept != 1 {
			t.Fatalf("keep called %d times, want 1", kept)
		}
	})

	t.Run("ended with live context and terminal error returns nil", func(t *testing.T) {
		m := newTestModel(true, nil)
		kept := 0
		if err := m.finish(t.Context(), ttyErr, func(wm.Layout) { kept++ }); err != nil {
			t.Fatalf("finish() = %v, want nil", err)
		}
		if kept != 1 {
			t.Fatalf("keep called %d times, want 1", kept)
		}
	})

	t.Run("not ended with live context returns terminal error and skips keep", func(t *testing.T) {
		m := newTestModel(false, nil)
		kept := 0
		if err := m.finish(t.Context(), ttyErr, func(wm.Layout) { kept++ }); !errors.Is(err, ttyErr) {
			t.Fatalf("finish() = %v, want %v", err, ttyErr)
		}
		if kept != 0 {
			t.Fatalf("keep called %d times, want 0", kept)
		}
	})

	t.Run("not ended with canceled context returns nil and skips keep", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		m := newTestModel(false, nil)
		kept := 0
		if err := m.finish(ctx, ttyErr, func(wm.Layout) { kept++ }); err != nil {
			t.Fatalf("finish() = %v, want nil", err)
		}
		if kept != 0 {
			t.Fatalf("keep called %d times, want 0", kept)
		}
	})

	t.Run("unrestored kept layout skips keep", func(t *testing.T) {
		m := newTestModel(true, &wm.Layout{})
		kept := 0
		if err := m.finish(t.Context(), nil, func(wm.Layout) { kept++ }); err != nil {
			t.Fatalf("finish() = %v, want nil", err)
		}
		if kept != 0 {
			t.Fatalf("keep called %d times, want 0 when m.kept is non-nil", kept)
		}
	})
}

func startLiveTerminalPane(t *testing.T, id int) *cards.Terminal {
	t.Helper()
	dir := t.TempDir()
	shell := "/bin/sh"
	if runtime.GOOS == "windows" {
		shell = "cmd.exe"
	}
	env := &cards.Env{
		Theme:    theme.Plain(),
		Keys:     keys.Default(),
		Ctx:      t.Context(),
		Root:     dir,
		WorkDir:  func() string { return dir },
		Settings: func() map[string]string { return map[string]string{cards.TerminalShell: shell} },
	}
	pane := cards.NewTerminal(env, id, dir)
	cmd := pane.Init()
	if cmd == nil {
		t.Fatal("Terminal.Init returned nil")
	}
	pane.Update(cmd())
	if !pane.Carries() {
		t.Skip("unable to start live interactive shell for terminal carry test")
	}
	t.Cleanup(func() { pane.Update(wm.EndedMsg{}) })
	return pane
}

func TestReopenUsesACarriedCardBeforeAnyReopen(t *testing.T) {
	carried := startLiveTerminalPane(t, 3)

	var reopened []string
	screens := []Screen{{
		ID: "terminal",
		Reopen: func(kit *Kit, key string, _ json.RawMessage) wm.Card {
			reopened = append(reopened, key)
			return kit.Terminal()
		},
	}}
	layout := &wm.Layout{
		Workspaces: []wm.WorkspaceLayout{{
			ID:    "1",
			Tiles: []wm.TileLayout{{Key: "terminal:3"}, {Key: "terminal:5"}},
		}},
	}
	w, err := New(t.Context(), screens, Options{
		Layout:  layout,
		Carried: map[string]wm.Card{"terminal:3": carried},
	})
	if err != nil {
		t.Fatalf("New() failed: %v", err)
	}
	t.Cleanup(func() {
		w.model.kit.WM.End(func(wm.Card) bool { return false })
	})
	w.model.Init()

	gotCarried, _ := w.model.kit.WM.Find("terminal:3")
	if gotCarried != carried {
		t.Fatalf("WM.Find(terminal:3) = %p, want carried card %p", gotCarried, carried)
	}
	if !slices.Equal(reopened, []string{"terminal:5"}) {
		t.Fatalf("Reopen called with %v, want [terminal:5]", reopened)
	}
	var made *cards.Terminal
	for _, c := range w.model.kit.WM.Cards() {
		if c == carried {
			continue
		}
		if pane, ok := c.(*cards.Terminal); ok {
			made = pane
		}
	}
	if made == nil {
		t.Fatal("reopened terminal pane not found in WM")
	}
	if made.ID() <= 3 {
		t.Fatalf("reopened terminal pane id = %d, want > 3", made.ID())
	}
}

func TestCarriedCardWithNoPlaceIsDiscarded(t *testing.T) {
	t.Run("unreferenced key in layout", func(t *testing.T) {
		orphan := &endedRecorder{key: "terminal:9"}
		layout := &wm.Layout{
			Workspaces: []wm.WorkspaceLayout{{
				ID:    "1",
				Tiles: []wm.TileLayout{{Key: "other"}},
			}},
		}
		w, err := New(t.Context(), nil, Options{
			Layout:  layout,
			Carried: map[string]wm.Card{"terminal:9": orphan},
		})
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		w.model.Init()
		if orphan.ended != 1 {
			t.Fatalf("orphan received %d EndedMsg, want 1", orphan.ended)
		}
	})

	t.Run("nil layout", func(t *testing.T) {
		orphan := &endedRecorder{key: "terminal:9"}
		w, err := New(t.Context(), nil, Options{
			Carried: map[string]wm.Card{"terminal:9": orphan},
		})
		if err != nil {
			t.Fatalf("New() failed: %v", err)
		}
		w.model.Init()
		if orphan.ended != 1 {
			t.Fatalf("orphan with nil layout received %d EndedMsg, want 1", orphan.ended)
		}
	})

	t.Run("New failure discards carried cards", func(t *testing.T) {
		orphan := &endedRecorder{key: "terminal:9"}
		badScreen := Screen{ID: "bad", Where: map[string]string{"": ""}}
		if _, err := New(t.Context(), []Screen{badScreen}, Options{
			Carried: map[string]wm.Card{"terminal:9": orphan},
		}); err == nil {
			t.Fatal("expected New() to fail for invalid screen context")
		}
		if orphan.ended != 1 {
			t.Fatalf("orphan after New failure received %d EndedMsg, want 1", orphan.ended)
		}
	})
}

func TestEndTellsEveryCardExceptTheHandedOnes(t *testing.T) {
	for _, kind := range []string{"leave", "quit"} {
		t.Run(kind, func(t *testing.T) {
			w, err := New(t.Context(), nil, Options{})
			if err != nil {
				t.Fatalf("New() failed: %v", err)
			}
			m := w.model
			ws, _ := m.kit.WM.AddWorkspace("1")
			handed := &endedRecorder{key: "handed"}
			closed := &endedRecorder{key: "closed"}
			m.kit.WM.Open(ws, handed)
			m.kit.WM.Open(ws, closed)
			m.kit.handed = map[wm.Card]bool{handed: true}

			var cmd tea.Cmd
			if kind == "leave" {
				cmd = m.leave()
			} else {
				cmd = m.quit()
			}
			if cmd == nil {
				t.Fatalf("%s() returned nil command", kind)
			}
			if closed.ended != 1 {
				t.Fatalf("unmarked card received %d EndedMsg, want 1", closed.ended)
			}
			if handed.ended != 0 {
				t.Fatalf("handed card received %d EndedMsg, want 0", handed.ended)
			}
		})
	}
}

func TestConflictingSavedShortcutsWarnOnInit(t *testing.T) {
	screens := []Screen{
		{ID: "one", Title: "One"},
		{ID: "two", Title: "Two"},
	}
	m, err := newModel(t.Context(), screens, Options{
		Keys: map[string][]string{
			"open.one": {"f9"},
			"open.two": {"f9"},
		},
	})
	if err != nil {
		t.Fatalf("newModel() failed: %v", err)
	}
	if len(m.kit.unapplied) != 1 {
		t.Fatalf("unapplied = %v, want 1 conflict", m.kit.unapplied)
	}
	m.kit.WM.SetSize(120, 40)
	m.kit.WM.SetDirect(false)
	cmd := m.Init()
	if cmd == nil {
		t.Fatal("Init() returned nil command")
	}
	if len(m.kit.unapplied) != 0 {
		t.Fatalf("unapplied after Init = %v, want cleared", m.kit.unapplied)
	}
	m.kit.WM.ToggleTray()
	for range 60 {
		m.kit.WM.Advance(1.0 / 60)
	}
	m.kit.WM.Redraw()
	plain := strings.Join(strings.Fields(ansi.Strip(m.kit.WM.View().Content)), " ")
	if !strings.Contains(plain, "Some shortcuts were not applied.") {
		t.Fatalf("tray view missing shortcut warning; got:\n%s", plain)
	}
}

func TestKitMoveResolvesRelativeToWorkDirAndFormatsErrors(t *testing.T) {
	base := t.TempDir()
	sub := filepath.Join(base, "nested")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	m, err := newModel(t.Context(), nil, Options{})
	if err != nil {
		t.Fatalf("newModel() failed: %v", err)
	}
	if err := m.kit.Move(base); err != nil {
		t.Fatalf("Move(base) failed: %v", err)
	}
	if err := m.kit.Move("nested"); err != nil {
		t.Fatalf("Move(relative) failed: %v", err)
	}
	if got := m.kit.Env.WorkDir(); got != sub {
		t.Fatalf("WorkDir() = %q, want %q", got, sub)
	}
	missing := filepath.Join(sub, "does-not-exist")
	err = m.kit.Move("does-not-exist")
	if err == nil {
		t.Fatal("Move(missing) succeeded, want error")
	}
	if want := missing + " does not exist."; err.Error() != want {
		t.Fatalf("Move(missing) error = %q, want %q", err.Error(), want)
	}
}

func TestOptionsDirectorySetsInitialWorkDir(t *testing.T) {
	want := t.TempDir()
	m, err := newModel(t.Context(), nil, Options{Directory: want})
	if err != nil {
		t.Fatalf("newModel() failed: %v", err)
	}
	if got := m.kit.Env.WorkDir(); got != want {
		t.Fatalf("WorkDir() = %q, want %q", got, want)
	}
	if m.kit.Env.ProjectDir != want || m.kit.Env.Root != want {
		t.Fatalf("ProjectDir=%q Root=%q, want %q", m.kit.Env.ProjectDir, m.kit.Env.Root, want)
	}
}

func TestMountPreservesKitIdentityForFollowersAndReporters(t *testing.T) {
	var bound, mountedKit *Kit
	reported := 0
	bind := func(kit *Kit) {
		if kit != nil && bound != kit {
			bound = kit
			kit.Report(func(*wm.Status) { reported++ })
		}
	}
	screens := []Screen{
		{
			ID: "chat",
			Start: func(kit *Kit) tea.Cmd {
				bind(kit)
				return nil
			},
			Follows: map[string]func(*Kit, string) tea.Cmd{
				"agent.model": func(kit *Kit, _ string) tea.Cmd {
					bind(kit)
					return nil
				},
			},
		},
		{
			ID:   "agent",
			Area: "agent",
			Open: func(kit *Kit, _ string) tea.Cmd {
				mountedKit = kit
				_, cmd := kit.Show("agent", cards.NewPage(kit.Env, cards.PageSpec{Title: "Agent", Key: "agent"}))
				return cmd
			},
		},
	}

	m, err := newModel(t.Context(), screens, Options{Settings: map[string]string{"agent.model": `"initial"`}})
	if err != nil {
		t.Fatalf("newModel() failed: %v", err)
	}
	if len(m.kit.reports) != 1 {
		t.Fatalf("initial report count = %d, want 1", len(m.kit.reports))
	}

	hub, cmd, ok := m.kit.Mount("agent", "")
	if !ok || hub == nil {
		t.Fatalf("Mount(agent) = (%v, %v, %v), want non-nil hub and ok=true", hub, cmd, ok)
	}
	if cmd != nil {
		t.Fatal("Mount(agent) returned overlay command for first mounted Show, want nil")
	}
	if mountedKit != m.kit {
		t.Fatalf("Mount passed distinct Kit pointer %p, want canonical %p", mountedKit, m.kit)
	}

	// Updating a setting from the mounted screen and then from the main kit must keep one status bar reporter.
	mountedKit.Changed("agent.model", `"switched"`)
	m.kit.Changed("agent.model", `"again"`)
	if len(m.kit.reports) != 1 {
		t.Fatalf("report count after mounted and main Changed = %d, want 1", len(m.kit.reports))
	}
	for _, report := range m.kit.reports {
		report(&wm.Status{})
	}
	if reported != 1 {
		t.Fatalf("status reporter ran %d times, want 1", reported)
	}

	// Calls to Show after Mount returns must open overlays normally rather than reusing the finished mount.
	later, overlayCmd := mountedKit.Show("later", cards.NewPage(mountedKit.Env, cards.PageSpec{Title: "Later", Key: "later"}))
	if later == nil || overlayCmd == nil {
		t.Fatalf("post-Mount Show returned (%v, %v), want hub and overlay command", later, overlayCmd)
	}
}
