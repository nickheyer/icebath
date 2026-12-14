package tui

import (
	"errors"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/ui/cards"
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
