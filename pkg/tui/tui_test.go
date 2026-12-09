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

// drain runs the command and every command it returns, the way the UI loop does, and collects the setting changes sent to the cards.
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

// TestChangedTellsTheValueInUse checks that a change with the form that the settings service shows, which refers to a variable, reaches
// the setting followers only after Changed reads the value in use. A value already in use reaches them unchanged and is not read again.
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
		t.Fatalf("a value in use was read %d times and reached the followers as %v, %v", reads, heard, told)
	}
	told = drain(k.Changed("terminal.shell", `"${SHELL}"`))
	if reads != 1 || !slices.Equal(heard, []string{`"/bin/bash"`, `"/bin/zsh"`}) || len(told) != 1 || told[0].Value != `"/bin/zsh"` {
		t.Fatalf("a value that refers to a variable was read %d times and reached the followers as %v, %v", reads, heard, told)
	}
	if k.values["terminal.shell"] != `"/bin/zsh"` {
		t.Fatalf("the value kept for screens that follow it later is %q", k.values["terminal.shell"])
	}
	// A value that cannot be read for use does not reach any follower or card, and the reference is never sent instead.
	failing = true
	told = drain(k.Changed("terminal.shell", `"${OTHER}"`))
	if len(told) != 0 || len(heard) != 2 || k.values["terminal.shell"] != `"/bin/zsh"` {
		t.Fatalf("a value that could not be read still reached the followers or cards: %v, %v", heard, told)
	}
	// A kit that reads nothing sends every value unchanged.
	bare := &Kit{shared: &shared{screens: screens, settings: map[string]string{}, values: map[string]string{}}}
	if told := drain(bare.Changed("terminal.shell", `"${SHELL}"`)); len(told) != 1 || heard[len(heard)-1] != `"${SHELL}"` {
		t.Fatalf("a kit that reads nothing sent %v, %v", heard, told)
	}
}

// counted is a card that counts how often it is drawn.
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

// TestRereadDrawsItsCardOnlyWhenItChangedSomething checks that a reading that finds the content that its card already shows reaches the UI
// loop and does not draw any card. A reading that changes its card content draws that card again and no other card, and a reading with
// nothing to check never reaches the UI loop.
func TestRereadDrawsItsCardOnlyWhenItChangedSomething(t *testing.T) {
	m := &model{kit: &Kit{WM: wm.New()}}
	m.kit.WM.SetSize(80, 24)
	space, _ := m.kit.WM.AddWorkspace("1")
	one, other := &counted{name: "one"}, &counted{name: "other"}
	m.kit.WM.Open(space, one)
	m.kit.WM.Open(space, other)
	// The cards draw through 240 frames so their opening animations finish.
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
		t.Error("a reading that changed nothing asked for something to be done")
	}
	m.View()
	if now := [2]int{one.drawn, other.drawn}; now != before {
		t.Errorf("a reading that changed nothing drew the cards %v more times, want [0 0]", [2]int{now[0] - before[0], now[1] - before[1]})
	}
	m.Update(read("read again"))
	m.View()
	if now := [2]int{one.drawn - before[0], other.drawn - before[1]}; now != [2]int{1, 0} {
		t.Errorf("a reading that changed what its card shows drew the cards %v more times, want [1 0]", now)
	}
	if msg := Reread(one, func() func() bool { return nil })(); msg != nil {
		t.Errorf("a reading with nothing to look at reached the UI loop as %T", msg)
	}
}
