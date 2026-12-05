package keys

import (
	"runtime"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Keymap context of the keys pressed after the leader key, whose actions are named for what they fire: leader. and the id of an action or
// a command
const Leader = "leader"

// Action of the leader key itself, pressed before a key of the Leader context, so a terminal that keeps modifier chords for itself still
// reaches every action through two plain presses
const LeaderID = "leader"

// Actions of the Leader context that stand for the leader key itself rather than an action: the leader pressed twice, which reaches the
// window as itself, and a key that closes the keys after the leader doing nothing
const (
	literalID = LeaderID + ".literal"
	cancelID  = LeaderID + ".cancel"
)

// Leading returns a key after the leader: an action of the Leader context that fires the action or command with the target id. The leader
// sheet lists it on its group's rows, after the group's name. The empty group is for icebath's own keys, and the menu group, which the
// sheet lists last, is for the sheet's own controls: the leader pressed twice and cancel. Screens declare the keys after the leader for
// their own actions with Leading, as the kit declares the window manager's keys.
func Leading(group, target, label, doc string, chords ...string) Action {
	return Action{ID: LeaderID + "." + target, Context: Leader, Label: label, Doc: doc, Default: chords, Group: group, Refuse: refuseAfter}
}

// Action or command a key after the leader fires, false for an action of no key after the leader and for the two that stand for the
// leader key itself
func LeadsTo(id string) (string, bool) {
	target, ok := strings.CutPrefix(id, LeaderID+".")
	if !ok || id == literalID || id == cancelID {
		return "", false
	}
	return target, true
}

// Whether the action stands for the leader pressed twice, which the sheet lists with the leader's own key
func Literal(id string) bool { return id == literalID }

// Whether the action stands for the key that closes the keys after the leader doing nothing
func Cancels(id string) bool { return id == cancelID }

// What a key pressed after the leader asks for
type Second struct {
	// Targets has the actions and commands that the press fires. A key after the leader has one action, so there are several only when
	// one press spells several keys, such as a shifted symbol and its base key, and the first that applies to the focused window wins
	Targets []string
	// The leader pressed again, which reaches the window as itself
	Again bool
	// A key that closes the keys after the leader and does nothing more, such as esc
	Cancel bool
}

// Whether the key asks for nothing the leader knows, which closes the keys after the leader with nothing done
func (s Second) Unknown() bool { return !s.Again && !s.Cancel && len(s.Targets) == 0 }

// What a key pressed after the leader asks for: the leader again, a key that only closes the keys after the leader, or the actions and
// commands its keys after the leader fire. Nothing for a key none of them holds
func (m *Map) After(msg tea.KeyPressMsg) Second {
	if slices.Contains(m.Lookup([]string{Global}, msg), LeaderID) {
		return Second{Again: true}
	}
	var out Second
	for _, id := range m.Lookup([]string{Leader}, msg) {
		if a, _ := m.Action(id); a.Context != Leader {
			continue
		}
		if id == cancelID {
			if len(out.Targets) == 0 {
				return Second{Cancel: true}
			}
			continue
		}
		if target, ok := LeadsTo(id); ok {
			out.Targets = append(out.Targets, target)
		}
	}
	return out
}

// Whether the key press is the leader key
func (m *Map) Leads(msg tea.KeyPressMsg) bool {
	return slices.Contains(m.Lookup([]string{Global}, msg), LeaderID)
}

// Keys to press for the action as text names them: the leader's key and then the key after it for a key after the leader, the leader's
// key alone for the leader pressed twice, the action's own key for any other. Empty while one of them is unbound
func (m *Map) Sequence(id string) string {
	a, ok := m.Action(id)
	if !ok || a.Context != Leader {
		return m.Display(id)
	}
	lead := m.Display(LeaderID)
	key := m.Display(id)
	if id == literalID {
		key = lead
	}
	if lead == "" || key == "" {
		return ""
	}
	return lead + " " + key
}

// Every way to press the action as text names it: the keys of an action space separated as DisplayAll spells them, and the sequences of a
// key after the leader comma separated, each led by the leader's key. Empty while it is unbound
func (m *Map) Sequences(id string) string {
	a, ok := m.Action(id)
	if !ok || a.Context != Leader {
		return m.DisplayAll(id)
	}
	lead := m.Display(LeaderID)
	if lead == "" {
		return ""
	}
	if id == literalID {
		return lead + " " + lead
	}
	var out []string
	for _, chord := range m.Sendable(id) {
		out = append(out, lead+" "+Format(chord))
	}
	return strings.Join(out, ", ")
}

// Reach returns the keys that fire the action, its own key before a leader sequence.
// It is empty while neither is bound.
func (m *Map) Reach(id string) string {
	if own := m.Display(id); own != "" {
		return own
	}
	led := LeaderID + "." + id
	if _, ok := m.Action(led); !ok {
		return ""
	}
	return m.Sequence(led)
}

// Pressed returns the key that a window's button shows for the action: the first of enter, esc, y and n among the action's keys that the
// terminal can send, as a legend spells it. It is empty for an action without one of those keys, and the button then takes a number.
func (m *Map) Pressed(id string) string {
	for _, chord := range m.Sendable(id) {
		switch chord {
		case "enter", "esc", "y", "n":
			return Format(chord)
		}
	}
	return ""
}

// Why a chord can't be the leader key, empty when it can: a key that types text would be lost to every window, and enter, tab, esc and
// backspace alone are every window's own
func refuseLeader(_ *Map, chord string) string {
	p, err := parse(chord)
	if err != nil {
		return ""
	}
	switch {
	case p.mods&^tea.ModShift == 0 && (p.name == "" || p.name == "space"):
		return "it types text, which every window would lose to the leader"
	case p.mods == 0 && slices.Contains([]string{"enter", "tab", "esc", "backspace"}, p.name):
		return "every window needs " + Format(chord) + " for itself"
	}
	return ""
}

// Why a chord can't follow the leader, empty when it can: the leader's own key pressed after it reaches the window as itself
func refuseAfter(m *Map, chord string) string {
	if slices.Contains(m.Keys(LeaderID), chord) {
		return "the leader pressed twice sends " + Format(chord) + " to the window"
	}
	return ""
}

// Why the leader pressed twice takes no key of its own: it is pressed with the leader's key, whatever that is
func refuseLiteral(*Map, string) string {
	return "the leader key pressed twice is what sends it to the window"
}

// leaders returns the leader key and the window manager's keys after it: the windows, the layout, the spaces, the palette, the
// notifications and suspending to the shell in their groups, then the menu group with the leader pressed twice and cancel.
func leaders() []Action {
	leader := overlay(act(LeaderID, Global, "more keys", "Show the keys for windows, spaces and the prompt, then press one", "ctrl+x"))
	leader.Refuse = refuseLeader
	out := []Action{
		leader,
		Leading("window", "window.attention", "needs you", "Focus the window waiting for your input", "g"),
		Leading("window", "view.start", "read", "Read, search and copy the text of this window", "v"),
		Leading("window", "terminal.search", "find", "Search the text of this window", "/"),
		Leading("window", "window.cycle", "next window", "Focus the next window", "o", "."),
		Leading("window", "window.cycle.back", "previous window", "Focus the previous window", ","),
		Leading("window", "window.focus.left", "focus left", "Focus the window to the left", "h", "left"),
		Leading("window", "window.focus.down", "focus down", "Focus the window below", "j", "down"),
		Leading("window", "window.focus.up", "focus up", "Focus the window above", "k", "up"),
		Leading("window", "window.focus.right", "focus right", "Focus the window to the right", "l", "right"),
		Leading("window", "window.move.left", "move left", "Swap this window with the one to its left", "H", "shift+left"),
		Leading("window", "window.move.down", "move down", "Swap this window with the one below", "J", "shift+down"),
		Leading("window", "window.move.up", "move up", "Swap this window with the one above", "K", "shift+up"),
		Leading("window", "window.move.right", "move right", "Swap this window with the one to its right", "L", "shift+right"),
		Leading("window", "window.close", "close window", "Close this window and keep its session running", "q"),
		Leading("layout", "window.zoom", "fullscreen", "Fill the space with this window, or go back", "z"),
		Leading("layout", "window.float", "float", "Float this window, or tile it again", "f"),
		Leading("layout", "window.master", "make main", "Swap this window with the main one", "enter"),
		Leading("layout", "window.grow", "grow", "Give the main windows more room", "=", "+"),
		Leading("layout", "window.shrink", "shrink", "Give the main windows less room", "-"),
		Leading("layout", "layout.toggle", "layout", "Switch between the spiral and main column layouts", "w"),
		Leading("layout", "layout.reset", "reset sizes", "Put the window sizes back", "r"),
		Leading("layout", "layout.main.more", "more main windows", "Add a window to the main column", ">"),
		Leading("layout", "layout.main.fewer", "fewer main windows", "Remove a window from the main column", "<"),
		Leading("layout", "layout.split", "flip split", "Flip this window's split direction", "S"),
		Leading("layout", "tabs.cycle", "next tab", "Show this window's next tab", "tab"),
		Leading("layout", "tabs.cycle.back", "previous tab", "Show this window's previous tab", "shift+tab"),
		Leading("layout", "tabs.join", "tab in", "Put this window into the one beside it as a tab", "I"),
		Leading("layout", "tabs.split", "tab out", "Move this tab to its own window", "O"),
		Leading("space", "workspace.new", "new space", "Open a new space", "c"),
		Leading("space", "workspace.next", "next space", "Show the next space", "]"),
		Leading("space", "workspace.prev", "previous space", "Show the previous space", "["),
		Leading("space", "workspace.close", "close space", "Close this space and keep its sessions running", "Q"),
		Leading("session", "session.expand", "expand output", "Expand every tool call and result", "E"),
		Leading("session", "session.collapse", "collapse output", "Collapse every tool call and result", "C"),
		Leading("session", "session.thinking", "reasoning", "Expand or collapse model reasoning", "ctrl+t"),
		Leading("session", "session.scroll.top", "to top", "Scroll to the start of the session", "home"),
		Leading("session", "session.scroll.end", "to bottom", "Scroll to the end and follow new output", "end"),
		Leading("terminal", "terminal.prompt.prev", "previous prompt", "Scroll to the previous shell prompt", "{"),
		Leading("terminal", "terminal.prompt.next", "next prompt", "Scroll to the next shell prompt", "}"),
		Leading("window", "select.all", "select all", "Select all text in this window", "A"),
		Leading("terminal", "terminal.clear", "clear scrollback", "Clear the scrollback", "ctrl+l"),
		// Restart takes no ctrl chord, since Emacs saves with C-x C-s and quits with C-x C-c.
		Leading("terminal", "terminal.restart", "restart shell", "Restart the shell in the same folder", "Z"),
		Leading("terminal", "terminal.lock", "lock keys", "Send every key to the shell, the leader too, or stop", "ctrl+k"),
	}
	for i := 1; i <= 9; i++ {
		n := strconv.Itoa(i)
		out = append(out, quiet(Leading("space", "workspace."+n, "space "+n, "Show space "+n, n)))
	}
	literal := Leading("menu", "literal", "send to window", "Send the leader key itself to the window, for programs that use it")
	literal.Refuse = refuseLiteral
	cancel := quiet(Leading("menu", "cancel", "cancel", "Close the shortcut menu", "esc", "ctrl+g"))
	// Silencing has no default key after the leader, because no free key that bash, zsh and Emacs leave alone after ctrl+x reads as
	// silence. It is in the palette and on the notification tray, and the keymap can bind a key after the leader to it
	return append(out,
		Leading("", "palette", "palette", "Open the command palette", "space", ":"),
		Leading("", "notify.tray", "notifications", "Show or hide the notifications", "N"),
		Leading("", "notify.clear", "clear notifications", "Remove every notification", "D"),
		Leading("", "notify.silence", "silence notifications", "Turn pop-up notifications off or on"),
		Leading("", SuspendID, "suspend", "Suspend icebath to the shell, where fg brings it back", suspendKeys()...),
		literal,
		cancel,
	)
}

// Key after the leader that suspends icebath to the shell: ctrl+z, as Emacs has it after its own ctrl+x. None on Windows, which has no job
// control to take a program to the shell
func suspendKeys() []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	return []string{"ctrl+z"}
}
