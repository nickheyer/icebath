package cards

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
	"github.com/nickheyer/icebath/v2/pkg/term"
	"github.com/nickheyer/icebath/v2/pkg/ui/clip"
	"github.com/nickheyer/icebath/v2/pkg/ui/field"
	"github.com/nickheyer/icebath/v2/pkg/ui/keys"
	"github.com/nickheyer/icebath/v2/pkg/ui/lang"
	"github.com/nickheyer/icebath/v2/pkg/ui/render"
	"github.com/nickheyer/icebath/v2/pkg/ui/space"
	"github.com/nickheyer/icebath/v2/pkg/ui/theme"
	"github.com/nickheyer/icebath/v2/pkg/ui/wheel"
	"github.com/nickheyer/icebath/v2/pkg/ui/wm"
)

// Pause after output arrives before the window draws it, so bursts coalesce into one frame
const termFrame = 8 * time.Millisecond

// Minimum time between two takes of output while it keeps coming, so a program that writes fast reaches the UI loop once a frame
const termPace = time.Second / 30

// Quiet period after the last size change before the new size reaches the program and reflows the scrollback, so a drag reflows once
const resizeQuiet = 120 * time.Millisecond

// Window for a second or third click to extend a selection to the word or the row
const clickSpan = 400 * time.Millisecond

// Columns and rows a terminal starts with before its window has a size
const (
	termCols = 80
	termRows = 24
)

// Terminal is a window that runs a shell on a pseudo terminal. Every key goes to the shell, while the window keys still reach the manager.
type Terminal struct {
	env   *Env
	id    int
	sess  *term.Session
	err   error
	dir   string
	title string
	// titles has the title forms as last made, for the program's title and the window's language at that time
	titles     []string
	titlesFor  string
	titlesLang uint64
	// Rows scrolled back into the scrollback, zero to show the live screen
	scroll int
	// Wheel steps over the window so far and their pace, which sets how far the next step scrolls. nil before the first step
	turns *wheel.Wheel
	// Rows ever scrolled out as of the last frame, so the view keeps its place while output flows
	scrolled uint64
	sel      *term.Selection
	drag     bool
	// grip is the scrollbar's pointer state: the part under the pointer and the thumb held through a drag. bars has the scrollbar's cells
	// as last drawn, with the scrollbar and the look at that drawing.
	grip Grip
	bars struct {
		ok   bool
		at   Scrollbar
		look look
		col  []string
	}
	// paneW and paneH are the size of the window's content at the last paint: the program's columns and the scrollbar's rail, and the
	// program's rows plus a foot band's rows with the blank rows above it.
	paneW int
	paneH int
	// notes is the notice band's last layout (the question, or how the program ended)
	notes     noticeShot
	clicks    int
	clickAt   time.Time
	clickPos  term.Pos
	focused   bool
	hostFocus bool
	locked    bool
	// led is true when the last key a locked window sent on was the leader.
	led bool
	// ask is the question on the bottom row, or nil.
	ask       *question
	searching bool
	// Text searched for, edited with the keys every field shares
	query *field.Field
	// Query matches sorted by row, the index of the current match, and the first screen row at the time of the search. Rows above that row
	// count as unchanged since the search
	matches  []term.Match
	current  int
	found    uint64
	exit     *term.Exit
	starting bool
	closed   bool
	// Start time, last drawn spinner frame and program name for the start screen
	startAt time.Time
	spun    int
	program string
	// Directory from a saved layout for the next shell to start in. The shell starts in the usual directory when this one no longer exists
	saved string
	// Paints made as of the output last taken and when it was taken: output taken with no paint since says the window is out of sight, so it
	// parks, taking no more output until it is drawn again
	woke   uint64
	wokeAt time.Time
	parked bool
	// Columns and rows the program was last told, and when the window last changed size, a size that keeps changing told once it rests
	cols, rows int
	sized      time.Time
	fitting    bool
	// Progress state and percent as of the output last taken, state zero when no progress shows
	progress, percent int
	// Working directory shortened for the status line, and the full directory it came from
	shown, shownOf string
	// Line to type once the shell is up again
	pending string
	paste   bool
	w, h    int
	// Last frame painted, shown again while the program holds a synchronized update
	frame *uv.Buffer
	// Theme ID last given to the emulator for color queries, which changes when a style loads again under the same name
	themed theme.ID
	// Command line the window runs in place of an interactive shell, empty to run the shell
	line string
	// Program and arguments the window runs directly in place of a shell, empty to run the shell or a command line
	argv []string
	// Called once when the program ends, the window closes first or the program fails to start. It gets how the program ended and the text it
	// left on screen
	OnEnd func(TerminalEnd) tea.Cmd
	ended bool
	// Reading mode over the scrollback and the screen, made on first use
	reader *Reader
	// Paints made so far, whether anything the window paints changed since the last paint, and the look that paint used: a window drawn
	// again with nothing new, such as for a message every card takes, copies its last frame instead of drawing the screen again
	paints uint64
	dirty  bool
	look   look
	// The last frame as text for a window drawn from text, and the paint it was made from
	text   string
	textOf uint64
	textOK bool
	// Shell working directory read off the UI loop with the last output, empty before any output
	cwd string
}

// How a terminal program ended: the text it left on screen and in the scrollback, and its exit, nil when it never got to exit
type TerminalEnd struct {
	Output string
	Exit   *term.Exit
	// Error that kept the program from starting
	Err error
	// Whether the window was closed while the program still ran
	Closed bool
}

// Output arrived in a terminal session
type termWakeMsg struct {
	t *Terminal
	s *term.Session
	// Shell working directory when the output arrived, read off the UI loop
	cwd string
}

func (m termWakeMsg) Addressee() wm.Card { return m.t }

// A terminal program ended
type termExitMsg struct {
	t    *Terminal
	s    *term.Session
	exit term.Exit
}

func (m termExitMsg) Addressee() wm.Card { return m.t }

// A terminal started its program, or failed to
type termStartMsg struct {
	t   *Terminal
	s   *term.Session
	err error
	// Program start directory when a saved layout chose it, empty otherwise
	dir string
	// Columns and rows the program started with
	cols, rows int
}

func (m termStartMsg) Addressee() wm.Card { return m.t }

// Time for a terminal to look whether the size of its window rested
type termFitMsg struct {
	t *Terminal
}

func (m termFitMsg) Addressee() wm.Card { return m.t }

// termBusyMsg reports whether the window ran more than an idle shell at a restart.
type termBusyMsg struct {
	t    *Terminal
	s    *term.Session
	busy bool
}

func (m termBusyMsg) Addressee() wm.Card { return m.t }

// Builds terminal number id starting its shell in dir, the agent shell directory when empty
func NewTerminal(env *Env, id int, dir string) *Terminal {
	return &Terminal{env: env, id: id, dir: dir}
}

// Builds terminal number id running one command line through the shell in dir. The window closes when the command ends
func NewTerminalCommand(env *Env, id int, dir, line string) *Terminal {
	return &Terminal{env: env, id: id, dir: dir, line: strings.TrimSpace(line)}
}

// Builds terminal number id running a program with its arguments in dir without a shell. The window closes when the program ends well
// and stays open with its output when it fails
func NewTerminalArgv(env *Env, id int, dir string, argv []string) *Terminal {
	return &Terminal{env: env, id: id, dir: dir, argv: append([]string(nil), argv...)}
}

// The program in the terminal lays out its own screen, so a window drawn right to left keeps the program's column order
func (t *Terminal) KeepsOrder() bool { return true }

// Title returns the terminal's full title: the title that its program set, otherwise its command line, otherwise its number.
func (t *Terminal) Title() string { return t.Titles()[0] }

// Titles returns the terminal's title forms, longest first (wm.Titled): the title that its program set or its full command line, then the
// program's name alone, then the terminal's number, so the frame shows the longest form that fits whole. The forms are made again only
// after the program set another title or the window's language changed.
func (t *Terminal) Titles() []string {
	if t.titles != nil && t.titlesFor == t.title && t.titlesLang == lang.Version() {
		return t.titles
	}
	var forms []string
	switch {
	case t.title != "":
		forms = append(forms, strs.Line(t.title))
	case len(t.argv) > 0:
		name := filepath.Base(t.argv[0])
		forms = append(forms, strs.Line(name+" "+strings.Join(t.argv[1:], " ")), name)
	case t.line != "":
		first, _, _ := strings.Cut(t.line, " ")
		forms = append(forms, strs.Line(t.line), filepath.Base(first))
	}
	forms = append(forms, lang.T("Terminal %s", lang.Window().Number(t.id)))
	forms = slices.Compact(slices.DeleteFunc(forms, func(form string) bool { return form == "" }))
	t.titles, t.titlesFor, t.titlesLang = forms, t.title, lang.Version()
	return forms
}

func (t *Terminal) Glyph() string       { return t.env.Theme.Glyphs.Terminal }
func (t *Terminal) Key() string         { return "terminal:" + strconv.Itoa(t.id) }
func (t *Terminal) ID() int             { return t.id }
func (t *Terminal) MinSize() (int, int) { return 20, 5 }
func (t *Terminal) Selectable() bool    { return false }
func (t *Terminal) Tracks() bool        { return true }

// Raw reports whether the terminal takes every key as typed.
// It does while the shell runs and no search, reading mode or question is open.
func (t *Terminal) Raw() bool { return t.ask == nil && t.live() && !t.searching && !t.reading() }

// Whether reading mode holds the keys
func (t *Terminal) reading() bool { return t.reader != nil && t.reader.Active() }

// Answers reports whether the terminal has a use for the action.
// While the keys are locked, the shell gets every key the lock does not use.
func (t *Terminal) Answers(action string) bool {
	return !t.locked || !t.Raw() || action == "terminal.lock"
}

// CopySelection copies the rows read mode selected, or the cells the mouse selected.
// A live shell with nothing selected gets the interrupt key instead. An ended one copies its screen.
func (t *Terminal) CopySelection() (tea.Cmd, bool) {
	if t.reading() {
		return t.reader.CopySelection()
	}
	if t.sess == nil || t.sel == nil && t.live() {
		return nil, false
	}
	t.dirty = true
	return t.copy(), true
}

// SelectAll selects the screen and the scrollback.
func (t *Terminal) SelectAll() {
	t.selectAll()
	t.dirty = true
}

// Passes reports whether the window manager takes the key: the leader, and an alt key a global key binds.
// Every other key goes to the program, so readline's meta keys reach the shell.
// While the keys are locked, no key passes, and the window reads the key after the leader.
func (t *Terminal) Passes(k tea.KeyPressMsg) bool {
	if t.locked {
		return false
	}
	if t.env.Keys.Leads(k) {
		return true
	}
	// The interrupt key copies a selection the window drew, and reaches the shell while nothing is selected
	if t.sel != nil && slices.Contains(t.env.Keys.Lookup([]string{keys.Global}, k), "interrupt") {
		return true
	}
	if k.Mod&(tea.ModAlt|tea.ModSuper|tea.ModHyper|tea.ModMeta) == 0 && !keys.OptionAlt(k) {
		return false
	}
	return len(t.env.Keys.Lookup([]string{keys.Global}, k)) > 0
}

// Keymap contexts, the search bar ahead of the terminal keys and the field keys after them while it is open
func (t *Terminal) Contexts() []string {
	if t.ask != nil {
		return []string{keys.Confirm}
	}
	if t.reading() {
		return t.reader.Contexts()
	}
	if t.searching {
		return []string{keys.Search, keys.Terminal, keys.Text}
	}
	return []string{keys.Terminal}
}

// Reports whether the shell is running
func (t *Terminal) live() bool { return t.sess != nil && t.exit == nil && t.err == nil }

// Starts the shell
func (t *Terminal) Init() tea.Cmd { return t.start() }

// Window state kept in a saved layout: the shell working directory, or the start directory while the shell is not up
type terminalState struct {
	Dir string `json:"dir,omitempty"`
}

// Shell working directory for the next run. A window that runs one command saves nothing, since it does not come back
func (t *Terminal) State() any {
	if t.line != "" || len(t.argv) > 0 {
		return nil
	}
	return terminalState{Dir: t.Cwd()}
}

// Starts the next shell in the saved directory when it still exists, which the start looks at off the UI loop
func (t *Terminal) SetState(raw json.RawMessage) error {
	var st terminalState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	t.saved = st.Dir
	return nil
}

// Shell working directory: what the shell announced, otherwise what the kernel reported. The window reads both off the UI loop with the
// last output, because the frame asks for the directory on every draw. Until a running shell reports a directory, the directory it starts in
func (t *Terminal) Cwd() string {
	if t.sess != nil && t.cwd != "" {
		return t.cwd
	}
	return t.startDir()
}

// Start directory for a fresh shell: the saved layout directory when there is one, otherwise the window directory
func (t *Terminal) startDir() string {
	if t.saved != "" {
		return t.saved
	}
	return t.ownDir()
}

// Directory given to the window, otherwise the agent shell directory, otherwise the project root
func (t *Terminal) ownDir() string {
	if t.dir != "" {
		return t.dir
	}
	if t.env.WorkDir != nil {
		return t.env.WorkDir()
	}
	return t.env.Root
}

// Window and app values the program start needs, read on the UI loop so the start off the loop reads neither
type launch struct {
	// Shell named in the settings, empty to use the default shell, which the start looks for off the UI loop because that reads the disk
	shell term.Command
	line  string
	argv  []string
	// Directory to start in, and the fallback directory when that one no longer exists, empty unless a saved layout chose the first
	dir, fallback string
	// Extra variables the app adds on top of this process environment, and the icebath version passed to the shell
	env     []string
	version string
}

// Collects the launch values from the window and the app on the UI loop when the program starts
func (t *Terminal) plan() launch {
	l := launch{line: t.line, argv: t.argv, dir: t.startDir(), version: t.env.Version}
	if len(t.argv) == 0 {
		if own, named := t.env.OwnShell(); named {
			l.shell = own
		}
	}
	if t.saved != "" {
		l.fallback = t.ownDir()
	}
	if t.env.ShellEnv != nil {
		l.env = t.env.ShellEnv()
	}
	return l
}

// Program name for the start screen, empty while the default shell is still unknown
func (l launch) name() string {
	switch {
	case len(l.argv) > 0:
		return filepath.Base(l.argv[0])
	case l.shell.Path != "":
		return filepath.Base(l.shell.Path)
	}
	return ""
}

// Builds the command the window runs: the given program, otherwise the shell on its own or running the line, in the start directory or in
// the fallback once the start directory is gone, with this process environment and the terminal variables. It reads the disk, so it runs
// off the UI loop
func (l launch) command() term.Command {
	var cmd term.Command
	if len(l.argv) > 0 {
		cmd = term.Command{Path: l.argv[0], Args: l.argv[1:]}
	} else {
		cmd = l.shell
		if cmd.Path == "" {
			cmd = term.DefaultShell()
		}
		if l.line != "" {
			cmd = lineCommand(cmd, l.line)
		}
	}
	cmd.Dir = l.dir
	if l.fallback != "" && !fsx.IsDir(cmd.Dir) {
		cmd.Dir = l.fallback
	}
	cmd.Env = append(term.Environ(os.Environ(), l.version), l.env...)
	cmd.Env = append(cmd.Env, "ICEBATH=1")
	return cmd
}

// The shell running one command line and ending with it, in the flag form each shell family takes
func lineCommand(shell term.Command, line string) term.Command {
	base := strings.ToLower(filepath.Base(shell.Path))
	switch {
	case strings.HasPrefix(base, "cmd"):
		shell.Args = []string{"/C", line}
	case strings.HasPrefix(base, "pwsh"), strings.HasPrefix(base, "powershell"):
		shell.Args = []string{"-NoLogo", "-Command", line}
	default:
		shell.Args = []string{"-c", line}
	}
	return shell
}

// App setting value for the key, empty when the app has no such setting
func (t *Terminal) setting(key string) string {
	if t.env.Settings == nil {
		return ""
	}
	return t.env.Settings()[key]
}

// Scrollback rows the settings ask for, the terminal default when the setting is missing or not a count
func (t *Terminal) scrollback() int {
	if n, err := strconv.Atoi(t.setting(TerminalScrollback)); err == nil && n >= 0 {
		return n
	}
	return term.DefaultScrollback
}

// Starts the shell off the event loop at the window size while the window shows a spinner. The program, its folder and its environment are
// looked up off the loop too, because that reads the disk
func (t *Terminal) start() tea.Cmd {
	if t.starting {
		return nil
	}
	l := t.plan()
	t.starting, t.startAt, t.spun, t.program, t.saved = true, time.Now(), 0, l.name(), ""
	th := t.env.Theme
	opts := term.Options{Scrollback: t.scrollback(), Fg: th.Text, Bg: th.Surface, Cursor: th.Ice, Version: "icebath(" + t.env.Version + ")"}
	cols, rows := t.w, t.h
	if cols <= 0 || rows <= 0 {
		cols, rows = termCols, termRows
	}
	return func() tea.Msg {
		cmd := l.command()
		s, err := term.Open(cmd, cols, rows, opts)
		msg := termStartMsg{t: t, s: s, err: err, cols: cols, rows: rows}
		if l.fallback != "" {
			msg.dir = cmd.Dir
		}
		return msg
	}
}

// Ends the shell off the event loop and starts it again in its directory. The new shell starts while the old one ends
func (t *Terminal) restart() tea.Cmd {
	if t.starting {
		return nil
	}
	old := t.sess
	if old != nil {
		// The folder the shell was last in wins over one a saved layout asked for, which the start otherwise takes
		if t.cwd != "" {
			t.dir, t.saved = t.cwd, ""
		}
		go old.Close()
	}
	t.sess, t.exit, t.err = nil, nil, nil
	t.sel, t.scroll, t.scrolled = nil, 0, 0
	t.title, t.cwd = "", ""
	t.matches, t.current, t.found = nil, 0, 0
	t.progress, t.percent, t.parked = 0, 0, false
	return t.start()
}

// Waits off the event loop for output, then lets a frame pass before the window takes it. While output keeps coming, each take also waits
// until a full frame has passed since the previous take, so a burst draws once and a fast writer reaches the UI loop once a frame. finish
// reports when the program ends
func (t *Terminal) wait(s *term.Session, last time.Time) tea.Cmd {
	return func() tea.Msg {
		select {
		case <-s.Wake():
		case <-s.Done():
			return nil
		}
		time.Sleep(max(termFrame, termPace-time.Since(last)))
		return termWakeMsg{t: t, s: s, cwd: s.Cwd()}
	}
}

// Waits off the event loop for the program to end, which the window hears of even while it is out of sight and takes no output
func (t *Terminal) finish(s *term.Session) tea.Cmd {
	return func() tea.Msg {
		<-s.Done()
		return termExitMsg{t: t, s: s, exit: s.Exit()}
	}
}

// Takes up the output left untaken while the window was out of sight once the window is drawn again, then waits for more
func (t *Terminal) unpark() {
	t.parked = false
	if !t.live() {
		return
	}
	t.woke, t.wokeAt = t.paints, time.Now()
	t.env.run(tea.Batch(t.drain(), t.wait(t.sess, t.wokeAt)))
}

// Returns the text the program left in the scrollback and on the screen, with soft wrapped rows joined and trailing blank rows dropped
func (t *Terminal) Output() string {
	if t.sess == nil {
		return ""
	}
	e := t.sess.Emu
	w, h := e.Size()
	first := e.Base() - uint64(e.ScrollbackLen())
	last := e.Base() + uint64(max(h-1, 0))
	text := e.Text(term.Selection{Anchor: term.Pos{Row: first}, Head: term.Pos{Row: last, Col: max(w-1, 0)}, Mode: term.SelLines})
	return strings.TrimRight(text, " \n")
}

// Reports how the program ended to the owner once, reading the text the program left only when an owner exists
func (t *Terminal) end(e TerminalEnd) tea.Cmd {
	if t.ended || t.OnEnd == nil {
		return nil
	}
	t.ended = true
	e.Output = t.Output()
	return t.OnEnd(e)
}

// Ends the shell and waits for it, for a program shutting down
func (t *Terminal) Close() {
	t.closed = true
	if t.sess != nil {
		t.sess.Close()
	}
}

// Types a line into the shell, starting it again first when it has ended
func (t *Terminal) Run(line string) tea.Cmd {
	line = strings.TrimSpace(line)
	if line == "" {
		return nil
	}
	if !t.live() {
		t.pending = line
		return t.restart()
	}
	t.sess.Input([]byte(line + "\r"))
	t.scroll, t.dirty = 0, true
	return nil
}

// Counts a message before the window takes it: the window paints differently after program output and after user input in the window, and
// an ended program and messages the window does not take may change what other cards show. A pointer moving over the window changes the
// paint only while it drags a selection, which motion marks itself
func (t *Terminal) count(msg tea.Msg) {
	switch msg.(type) {
	case termWakeMsg, wm.ActionMsg, SettingChangedMsg, keys.ChangedMsg, tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg, tea.MouseClickMsg,
		tea.MouseReleaseMsg, tea.MouseWheelMsg:
		t.dirty = true
	case termStartMsg, termExitMsg, wm.ClosedMsg:
		t.dirty = true
		Stir()
	case wm.FocusMsg, tea.FocusMsg, tea.BlurMsg, tea.KeyReleaseMsg, tea.MouseMotionMsg, termFitMsg:
	default:
		Stir()
	}
}

func (t *Terminal) Update(msg tea.Msg) (wm.Card, tea.Cmd) {
	t.count(msg)
	switch msg := msg.(type) {
	case termStartMsg:
		if msg.t != t {
			return t, nil
		}
		return t, t.started(msg)
	case termWakeMsg:
		if msg.s != t.sess {
			return t, nil
		}
		t.cwd = msg.cwd
		drained := t.drain()
		// A line waiting for the shell goes in once its prompt is out, so the line is echoed once and after the prompt
		if t.pending != "" {
			msg.s.Input([]byte(t.pending + "\r"))
			t.pending = ""
		}
		if t.exit != nil {
			return t, drained
		}
		// Output taken with no paint since says the window is out of sight: it takes no more until it is drawn again, costing nothing
		// meanwhile, while finish still reports when the program ends
		if t.paints == t.woke && t.env.Send != nil {
			t.parked = true
			return t, drained
		}
		t.woke, t.wokeAt = t.paints, time.Now()
		return t, tea.Batch(drained, t.wait(msg.s, t.wokeAt))
	case termFitMsg:
		if wait := resizeQuiet - time.Since(t.sized); wait > 0 {
			return t, t.settle(wait)
		}
		t.fitting = false
		t.resize()
		return t, nil
	case termExitMsg:
		if msg.s != t.sess || t.exit != nil {
			return t, nil
		}
		exit := msg.exit
		t.exit = &exit
		t.sel, t.drag, t.parked = nil, false, false
		drained := t.drain()
		ended := t.end(TerminalEnd{Exit: &exit, Closed: t.closed})
		if t.closed {
			return t, tea.Batch(drained, ended)
		}
		level := wm.Info
		failed := exit.Err != nil || exit.Signal != "" || exit.Code != 0
		if failed {
			level = wm.Warn
		}
		if failed && len(t.argv) > 0 {
			return t, tea.Batch(drained, ended, wm.Notify(lang.T("%s: %s", t.Title(), t.endedText()), level))
		}
		return t, tea.Batch(drained, ended, wm.Notify(lang.T("%s: %s", t.Title(), t.endedText()), level), wm.RequestClose(t))
	case termBusyMsg:
		return t, t.restartAsked(msg)
	case wm.FocusMsg:
		t.focused = msg.Focused
		// A window that loses the focus drops its question and its held leader.
		if !msg.Focused {
			t.led = false
			if t.ask != nil {
				t.ask, t.dirty = nil, true
			}
		}
		if t.live() {
			t.sess.Input(t.sess.Emu.Focus(msg.Focused && t.hostFocus))
		}
		return t, nil
	case tea.FocusMsg, tea.BlurMsg:
		_, t.hostFocus = msg.(tea.FocusMsg)
		if t.live() && t.focused {
			t.sess.Input(t.sess.Emu.Focus(t.hostFocus))
		}
		return t, nil
	case wm.ClosedMsg:
		t.closed = true
		ended := t.end(TerminalEnd{Exit: t.exit, Err: t.err, Closed: t.exit == nil})
		if s := t.sess; s != nil {
			go s.Close()
		}
		return t, ended
	case wm.ActionMsg:
		if q := t.ask; q != nil {
			t.ask = nil
			if msg.ID == "confirm.yes" {
				return t, q.yes()
			}
			return t, nil
		}
		return t, t.act(msg.ID)
	case ReaderFound:
		if t.reader != nil {
			t.reader.Found(msg)
			t.dirty = true
		}
		return t, nil
	case SettingChangedMsg:
		if msg.Key == TerminalScrollback && t.sess != nil {
			t.sess.Emu.SetScrollback(t.scrollback())
			t.scroll = min(t.scroll, t.sess.Emu.ScrollbackLen())
		}
		return t, nil
	case tea.KeyPressMsg:
		return t, t.key(msg)
	case tea.KeyReleaseMsg:
		if t.live() && !t.searching {
			t.sess.Input(t.sess.Emu.Key(keyOf(tea.Key(msg), true)))
		}
		return t, nil
	case tea.PasteMsg:
		if t.reading() {
			t.reader.Take(msg)
			return t, nil
		}
		if t.searching {
			if t.input().Take(msg) {
				t.find(true)
			}
			return t, nil
		}
		return t, t.pasteText(msg.Content)
	case tea.ClipboardMsg:
		if t.searching && t.input().Take(msg) {
			t.find(true)
			return t, nil
		}
		if !t.paste {
			return t, nil
		}
		t.paste = false
		return t, t.pasteText(msg.Content)
	case tea.MouseClickMsg:
		return t, t.click(msg)
	case tea.MouseMotionMsg:
		return t, t.motion(msg)
	case tea.MouseReleaseMsg:
		return t, t.release(msg)
	case tea.MouseWheelMsg:
		return t, t.wheel(msg)
	}
	return t, nil
}

// Adopts the started session, typing the line waiting for it, or keeps the error that stopped it
func (t *Terminal) started(msg termStartMsg) tea.Cmd {
	t.starting = false
	if msg.dir != "" {
		t.dir = msg.dir
	}
	if msg.err != nil {
		t.err = msg.err
		// The owner of a program run here with no shell gets the start error and reports it, so the window skips its own notice
		if len(t.argv) > 0 && t.OnEnd != nil {
			return t.end(TerminalEnd{Err: msg.err})
		}
		return tea.Batch(t.end(TerminalEnd{Err: msg.err}), wm.Notify(lang.T("The shell did not start: %s", lang.Error(msg.err)), wm.Error))
	}
	if t.closed {
		go msg.s.Close()
		return nil
	}
	t.sess, t.exit, t.err = msg.s, nil, nil
	t.cols, t.rows = msg.cols, msg.rows
	t.scrolled = msg.s.Emu.Scrolled()
	t.parked, t.woke, t.wokeAt = false, t.paints, time.Time{}
	if !t.resize() && t.searched() != "" {
		t.find(false)
	}
	if t.focused {
		msg.s.Input(msg.s.Emu.Focus(t.hostFocus))
	}
	return tea.Batch(t.wait(msg.s, t.wokeAt), t.finish(msg.s))
}

// Takes the events the program raised and keeps the view in place as rows scroll out, reading the emulator once
func (t *Terminal) drain() tea.Cmd {
	if t.sess == nil {
		return nil
	}
	c := t.sess.Emu.Take()
	if t.scroll > 0 && c.Scrolled > t.scrolled {
		t.scroll = min(t.scroll+int(c.Scrolled-t.scrolled), c.Scrollback)
	}
	t.scrolled = c.Scrolled
	if c.Alt {
		t.scroll = 0
	}
	t.progress, t.percent = c.Progress, c.Percent
	if t.searched() != "" {
		t.refind()
	}
	var cmds []tea.Cmd
	for _, ev := range c.Events {
		switch ev.Kind {
		case term.EventBell:
			if !t.focused || !t.hostFocus {
				cmds = append(cmds, wm.RequestAttention(t, wm.Pulse))
			}
		case term.EventTitle:
			t.title = ev.Text
		case term.EventClipboard:
			if strings.ContainsAny(ev.Body, "cs") || ev.Body == "" {
				cmds = append(cmds, clip.Copy(ev.Text))
			}
			if strings.Contains(ev.Body, "p") {
				cmds = append(cmds, tea.SetPrimaryClipboard(ev.Text))
			}
		case term.EventNotify:
			text := ev.Text
			if ev.Body != "" {
				text += ": " + ev.Body
			}
			cmds = append(cmds, wm.Notify(text, wm.Info))
			if !t.focused {
				cmds = append(cmds, wm.RequestAttention(t, wm.Pulse))
			}
		}
	}
	return tea.Batch(cmds...)
}

// Converts a key event for the emulator to encode
func keyOf(k tea.Key, release bool) term.Key {
	return term.Key{Code: k.Code, Shifted: k.ShiftedCode, Base: k.BaseCode, Text: k.Text, Mod: uv.KeyMod(k.Mod), Repeat: k.IsRepeat, Release: release}
}

// Sends a key to the shell, types into the search bar, or starts the shell again with enter once it ended
func (t *Terminal) key(msg tea.KeyPressMsg) tea.Cmd {
	if t.reading() {
		t.reader.Take(msg)
		return nil
	}
	if t.searching {
		if t.input().Take(msg) {
			t.find(true)
		}
		return nil
	}
	if !t.live() {
		switch {
		case msg.Code == tea.KeyEnter && t.ended:
			return wm.RequestClose(t)
		case msg.Code == tea.KeyEnter && !t.starting:
			return t.restart()
		}
		return nil
	}
	// A locked window sends the leader on at once.
	// The lock's key right after it unlocks the window instead of reaching the shell.
	if t.locked {
		if t.led && slices.Contains(t.env.Keys.After(msg).Targets, "terminal.lock") {
			t.led = false
			return t.act("terminal.lock")
		}
		t.led = t.env.Keys.Leads(msg)
	}
	t.sendKey(msg)
	return nil
}

// sendKey sends a key to the shell as typed.
func (t *Terminal) sendKey(msg tea.KeyPressMsg) {
	b := t.sess.Emu.Key(keyOf(tea.Key(msg), false))
	if len(b) == 0 {
		return
	}
	t.sess.Input(b)
	t.scroll = 0
	t.sel = nil
}

// Sends pasted text to the shell, bracketed when the shell asked for bracketed paste
func (t *Terminal) pasteText(text string) tea.Cmd {
	if !t.live() || text == "" {
		return nil
	}
	t.sess.Input(t.sess.Emu.Paste(text))
	t.scroll = 0
	return nil
}

// Carries out a keymap action
func (t *Terminal) act(id string) tea.Cmd {
	switch {
	case id == "view.start":
		if t.sess == nil {
			return nil
		}
		if t.reader == nil {
			t.reader = NewReader(t, t.env.Keys)
		}
		t.reader.Start(false)
		return nil
	case t.reading():
		cmd, _ := t.reader.Action(id)
		return cmd
	}
	if strings.HasPrefix(id, "search.") {
		return t.searchAction(id)
	}
	if strings.HasPrefix(id, "text.") && t.searching {
		before := t.searched()
		cmd, _ := t.input().Action(id)
		if t.searched() != before {
			t.find(true)
		}
		return cmd
	}
	switch id {
	case "terminal.copy":
		return t.copy()
	case "terminal.paste":
		t.paste = true
		return tea.ReadClipboard
	case "terminal.search":
		t.searching = !t.searching
		if t.searching {
			t.find(true)
		}
	case "terminal.scroll.up":
		t.scrollBy(max(t.h-1, 1))
	case "terminal.scroll.down":
		t.scrollBy(-max(t.h-1, 1))
	case "terminal.scroll.top":
		if t.sess != nil {
			t.scroll = t.sess.Emu.ScrollbackLen()
		}
	case "terminal.scroll.bottom":
		t.scroll = 0
	case "terminal.prompt.prev":
		return t.jumpPrompt(-1)
	case "terminal.prompt.next":
		return t.jumpPrompt(1)
	case "terminal.select.all":
		t.selectAll()
	case "terminal.lock":
		t.locked, t.led = !t.locked, false
		if t.locked {
			if key := t.env.key("terminal.lock"); key != "" {
				return wm.Notify(lang.T("All keys now go to the shell. Press %s to restore window shortcuts.", key), wm.Info)
			}
			return wm.Notify(lang.T("All keys now go to the shell."), wm.Info)
		}
		return wm.Notify(lang.T("Window shortcuts restored."), wm.Info)
	case "terminal.clear":
		if t.sess != nil {
			t.sess.Emu.ClearScrollback()
			t.scroll, t.sel = 0, nil
			t.find(false)
		}
	case "terminal.restart":
		// A restart ends any program the shell runs, so the window may ask first.
		if !t.live() {
			return t.restart()
		}
		// A window started on a program always asks. Only an idle shell restarts at once.
		s, program := t.sess, t.line != "" || len(t.argv) > 0
		return func() tea.Msg { return termBusyMsg{t: t, s: s, busy: program || s.Busy()} }
	}
	return nil
}

// restartAsked restarts an idle shell at once and asks first for anything else.
func (t *Terminal) restartAsked(msg termBusyMsg) tea.Cmd {
	if msg.s != t.sess {
		return nil
	}
	if !msg.busy {
		return t.restart()
	}
	t.ask, t.dirty = &question{Question: Question{Text: lang.T("Restart %s?", t.Title()), Verb: lang.T("restart")}, yes: t.restart}, true
	return nil
}

// Moves the view by n rows into the scrollback, negative toward the live screen
func (t *Terminal) scrollBy(n int) {
	if t.sess == nil || t.sess.Emu.AltScreen() {
		t.scroll = 0
		return
	}
	t.scroll = min(max(t.scroll+n, 0), t.sess.Emu.ScrollbackLen())
}

// Absolute row at the top of the view
func (t *Terminal) top() uint64 {
	return t.sess.Emu.Base() - uint64(t.scroll)
}

// Scrolls so that the row sits at the top of the view
func (t *Terminal) show(row uint64) {
	e := t.sess.Emu
	base := e.Base()
	switch {
	case row >= base:
		t.scroll = 0
	default:
		t.scroll = min(int(base-row), e.ScrollbackLen())
	}
}

// Scrolls to the previous or next shell prompt
func (t *Terminal) jumpPrompt(d int) tea.Cmd {
	if t.sess == nil {
		return nil
	}
	row, ok := t.sess.Emu.Prompt(t.top(), d)
	if !ok {
		return wm.Notify(lang.T("No more shell prompts found. Prompt navigation requires shell integration."), wm.Info)
	}
	t.show(row)
	return nil
}

// Selects every row kept
func (t *Terminal) selectAll() {
	if t.sess == nil {
		return
	}
	e := t.sess.Emu
	first := e.Base() - uint64(e.ScrollbackLen())
	last := e.Base() + uint64(t.h-1)
	t.sel = &term.Selection{Anchor: term.Pos{Row: first, Col: 0}, Head: term.Pos{Row: last, Col: max(t.w-1, 0)}, Mode: term.SelLines}
}

// Copies the selection, or the screen when nothing is selected
func (t *Terminal) copy() tea.Cmd {
	if t.sess == nil {
		return nil
	}
	e := t.sess.Emu
	sel := t.sel
	if sel == nil {
		base := e.Base()
		sel = &term.Selection{Anchor: term.Pos{Row: base}, Head: term.Pos{Row: base + uint64(t.h-1), Col: max(t.w-1, 0)}, Mode: term.SelLines}
	}
	text := e.Text(*sel)
	if strings.TrimSpace(text) == "" {
		return wm.Notify(lang.T("Nothing to copy."), wm.Info)
	}
	n := strings.Count(text, "\n") + 1
	return tea.Batch(clip.Copy(text), wm.Notify(lang.N(n, "Copied %d line.", "Copied %d lines.", n), wm.Success))
}

// posAt returns a content cell's position in absolute rows: a rail cell counts as the program's last column, and a cell in a foot band's
// rows as the program's last row.
func (t *Terminal) posAt(x, y int) term.Pos {
	return term.Pos{Row: t.top() + uint64(min(max(y, 0), max(t.h-1, 0))), Col: min(max(x, 0), max(t.w-1, 0))}
}

// Converts a pointer event for the emulator to encode
func mouseOf(mo tea.Mouse, kind term.MouseKind) term.Mouse {
	return term.Mouse{X: mo.X, Y: mo.Y, Button: mo.Button, Mod: uv.KeyMod(mo.Mod), Kind: kind}
}

// Sends a pointer event to the program when it tracks the mouse, reporting whether the program took it
func (t *Terminal) track(mo tea.Mouse, kind term.MouseKind) bool {
	if !t.live() || t.scroll > 0 {
		return false
	}
	// A cell in the scrollbar's rail reaches the program as its last column, and a cell in a band's rows at the foot as its last row
	mo.X, mo.Y = min(mo.X, max(t.w-1, 0)), min(mo.Y, max(t.h-1, 0))
	b, ok := t.sess.Emu.Mouse(mouseOf(mo, kind))
	if ok {
		t.sess.Input(b)
	}
	return ok
}

// click takes a press: on the scrollbar it pages or holds the thumb, and elsewhere it starts a selection, extends it to the word or row on
// repeated clicks, or pastes on the right button, unless the program tracks the mouse.
func (t *Terminal) click(msg tea.MouseClickMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.sess == nil {
		return nil
	}
	if msg.Button == tea.MouseLeft && t.onBar(mo.X, mo.Y) {
		t.pressBar(mo.Y)
		return nil
	}
	if t.track(mo, term.MousePress) {
		return nil
	}
	switch msg.Button {
	case tea.MouseRight:
		t.paste = true
		return tea.ReadClipboard
	case tea.MouseLeft:
	default:
		return nil
	}
	pos := t.posAt(mo.X, mo.Y)
	now := time.Now()
	if now.Sub(t.clickAt) < clickSpan && pos == t.clickPos {
		t.clicks++
	} else {
		t.clicks = 1
	}
	t.clickAt, t.clickPos = now, pos
	mode := term.SelChars
	switch {
	case mo.Mod&tea.ModAlt != 0:
		mode = term.SelBlock
	case t.clicks == 2:
		mode = term.SelWords
	case t.clicks >= 3:
		mode = term.SelLines
	}
	t.sel = &term.Selection{Anchor: pos, Head: pos, Mode: mode}
	t.drag = true
	t.extend(pos)
	return nil
}

// Moves the head of the selection to the position. In word and line modes both ends snap to word or row edges
func (t *Terminal) extend(pos term.Pos) {
	if t.sel == nil {
		return
	}
	e := t.sess.Emu
	s := t.sel
	s.Head = pos
	switch s.Mode {
	case term.SelWords:
		af, at := e.WordAt(t.clickPos)
		hf, ht := e.WordAt(pos)
		if pos.Row < t.clickPos.Row || (pos.Row == t.clickPos.Row && pos.Col < t.clickPos.Col) {
			s.Anchor, s.Head = at, hf
		} else {
			s.Anchor, s.Head = af, ht
		}
	case term.SelLines:
		af, at := e.LineAt(t.clickPos)
		hf, ht := e.LineAt(pos)
		if pos.Row < t.clickPos.Row {
			s.Anchor, s.Head = at, hf
		} else {
			s.Anchor, s.Head = af, ht
		}
	}
}

// motion moves the held scrollbar thumb, extends the dragged selection, or reports the motion to the program.
func (t *Terminal) motion(msg tea.MouseMotionMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.sess != nil {
		if top, held := t.grip.Drag(t.scrollbar(), mo.Y, mo.Button == tea.MouseLeft); held {
			t.scrollTop(top)
			return nil
		}
	}
	if t.drag && mo.Button == tea.MouseLeft {
		t.extend(t.posAt(mo.X, mo.Y))
		t.dirty = true
		return nil
	}
	t.track(mo, term.MouseMotion)
	return nil
}

// release ends a drag: it releases the scrollbar's thumb, or drops an empty selection and copies a real selection to the primary clipboard.
func (t *Terminal) release(msg tea.MouseReleaseMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.grip.Release() {
		t.dirty = true
		return nil
	}
	if !t.drag {
		t.track(mo, term.MouseRelease)
		return nil
	}
	t.drag = false
	if t.sel != nil && t.sel.Anchor == t.sel.Head && t.sel.Mode == term.SelChars {
		t.sel = nil
		return nil
	}
	if t.sel != nil {
		if text := t.sess.Emu.Text(*t.sel); strings.TrimSpace(text) != "" {
			return tea.SetPrimaryClipboard(text)
		}
	}
	return nil
}

// Scrolls the view, or the program when it tracks the mouse or scrolls the alternate screen with arrows
func (t *Terminal) wheel(msg tea.MouseWheelMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.sess == nil {
		return nil
	}
	// The wheel over the scrollbar scrolls the view, even for a program that follows the mouse
	if !t.onBar(mo.X, mo.Y) && t.track(mo, term.MouseWheel) {
		return nil
	}
	up := msg.Button == tea.MouseWheelUp
	if !up && msg.Button != tea.MouseWheelDown {
		return nil
	}
	// As far as Scroll speed and how fast the wheel turns say, a row a frame with a modifier held
	if t.turns == nil {
		t.turns = wheel.New()
	}
	dir := 1
	if up {
		dir = -1
	}
	rows := t.turns.Step(dir, msg.Mod&(tea.ModCtrl|tea.ModShift|tea.ModAlt) != 0, time.Now()) * dir
	if rows <= 0 {
		return nil
	}
	if t.live() && t.sess.Emu.AltScroll() {
		code := rune(tea.KeyDown)
		if up {
			code = tea.KeyUp
		}
		var b []byte
		for range rows {
			b = append(b, t.sess.Emu.Key(term.Key{Code: code})...)
		}
		t.sess.Input(b)
		return nil
	}
	t.scrollBy(-rows * dir)
	return nil
}

// Carries out a search bar action
func (t *Terminal) searchAction(id string) tea.Cmd {
	switch id {
	case "search.accept":
		t.searching = false
	case "search.close":
		t.searching = false
		t.query, t.matches = nil, nil
	case "search.next":
		t.step(1)
	case "search.prev":
		t.step(-1)
	}
	return nil
}

// Search query field, made on first use
func (t *Terminal) input() *field.Field {
	if t.query == nil {
		t.query = field.New("")
	}
	return t.query
}

// Text searched for, empty while no search is set
func (t *Terminal) searched() string {
	if t.query == nil {
		return ""
	}
	return t.query.Value()
}

// Finds the query again in every row, moving to the match nearest the view when asked
func (t *Terminal) find(move bool) {
	if t.sess == nil || t.searched() == "" {
		t.matches = nil
		return
	}
	t.matches, _, t.found = t.sess.Emu.Refind(t.searched(), nil, 0)
	if len(t.matches) == 0 {
		t.current = 0
		return
	}
	if move {
		top := t.top()
		t.current = len(t.matches) - 1
		for i := len(t.matches) - 1; i >= 0; i-- {
			if t.matches[i].Row <= top+uint64(t.h-1) {
				t.current = i
				break
			}
		}
		t.reveal()
	}
	t.current = min(t.current, len(t.matches)-1)
}

// Brings the matches up to date with the output since they were found, searching only the rows that may have changed since. The current
// match keeps its place as older matches drop off the front
func (t *Terminal) refind() {
	matches, gone, since := t.sess.Emu.Refind(t.searched(), t.matches, t.found)
	t.matches, t.found = matches, since
	t.current = min(max(t.current-gone, 0), max(len(t.matches)-1, 0))
}

// Moves to the next or previous match, wrapping around
func (t *Terminal) step(d int) {
	n := len(t.matches)
	if n == 0 {
		return
	}
	t.current = ((t.current+d)%n + n) % n
	t.reveal()
}

// Scrolls the least that brings the current match into view
func (t *Terminal) reveal() {
	if t.current >= len(t.matches) {
		return
	}
	row := t.matches[t.current].Row
	top := t.top()
	if row >= top && row < top+uint64(t.h) {
		return
	}
	t.show(row - uint64(min(int(row-(t.sess.Emu.Base()-uint64(t.sess.Emu.ScrollbackLen()))), t.h/2)))
}

// Takes the new window size. The program gets the size at once when the size had rested and otherwise once it rests again, so a drag
// through many sizes reflows the scrollback for the final size and not for every size on the way
func (t *Terminal) fit(w, h int) {
	if w == t.w && h == t.h {
		return
	}
	now := time.Now()
	rested := now.Sub(t.sized) >= resizeQuiet
	t.w, t.h, t.sized, t.dirty = w, h, now, true
	if rested || t.sess == nil || t.env.Send == nil {
		t.resize()
		return
	}
	if !t.fitting {
		t.fitting = true
		t.env.run(t.settle(resizeQuiet))
	}
}

// Asks again once the wait is over whether the size of the window rested
func (t *Terminal) settle(wait time.Duration) tea.Cmd {
	return tea.Tick(wait, func(time.Time) tea.Msg { return termFitMsg{t: t} })
}

// resize sends the program its area's size when it differs from the size sent last, forgetting what the old width placed, and reports
// whether it sent one. An ended program gets nothing, and its last screen stays unchanged.
func (t *Terminal) resize() bool {
	if !t.live() || t.closed || t.w <= 0 || t.h <= 0 || (t.w == t.cols && t.h == t.rows) {
		return false
	}
	t.cols, t.rows = t.w, t.h
	t.sess.Resize(t.w, t.h)
	e := t.sess.Emu
	t.sel, t.drag, t.dirty = nil, false, true
	t.scroll = min(t.scroll, e.ScrollbackLen())
	t.scrolled = e.Scrolled()
	if t.searched() != "" {
		t.find(false)
	}
	return true
}

// Whether the last frame painted still shows the window: nothing it paints changed since, at the same size and in the same theme
func (t *Terminal) kept(w, h int, look look) bool {
	return !t.dirty && t.sess != nil && t.frame != nil && t.frame.Width() == w && t.frame.Height() == h && t.look == look
}

// Paint paints the screen with the search, the selection, the scrollbar and the notice band over it, and copies the last frame while it
// still shows the window. A window parked out of sight takes its output again here, because a paint means the window is in sight.
func (t *Terminal) Paint(buf *uv.Buffer) {
	w, h := buf.Width(), buf.Height()
	t.paneW, t.paneH = w, h
	// The program never draws in the scrollbar's rail, so the scrollbar never covers its text, and nothing moves when it appears or
	// leaves. A band at the foot takes its rows and the blank rows above it from the program, which gets the real row count
	band := t.bandRows()
	t.fit(t.columns(w), max(h-band, 1))
	if t.parked {
		t.unpark()
	}
	th := t.env.Theme
	look := lookOf(th)
	if t.kept(w, h, look) {
		copyBuffer(buf, t.frame)
		return
	}
	t.dirty, t.look = false, look
	t.paints++
	if t.sess == nil {
		lines := t.startText()
		for i, line := range lines {
			t.paintText(buf, (h-len(lines))/2+i, line)
		}
		return
	}
	e := t.sess.Emu
	if th.ID() != t.themed {
		e.SetDefaults(th.Text, th.Surface, th.Ice)
		t.themed = th.ID()
	}
	if e.Synchronized() && t.frame != nil && t.frame.Width() == w && t.frame.Height() == h {
		// The screen held back is still owed, so the next paint looks again, and the hold ends on its own once it ran too long
		t.dirty = true
		copyBuffer(buf, t.frame)
		return
	}
	var current *term.Match
	if t.searched() != "" && t.current < len(t.matches) {
		m := t.matches[t.current]
		current = &m
	}
	e.Draw(buf, term.View{
		Scroll: t.scroll, Colors: th.Terminal, Fg: th.Text, Bg: th.Surface,
		SelFg: th.Bg, SelBg: th.Ice, Selection: t.sel,
		Matches: t.matches, MatchFg: th.On(th.SteelBright), MatchBg: th.SteelBright, Current: current, CurFg: th.Bg, CurBg: th.Accent,
	})
	if t.reading() {
		t.reader.MarkBuffer(buf, e.ScrollbackLen()-t.scroll, th)
	}
	clearOutside(buf, t.columns(w), h-band)
	if t.barShown() {
		t.paintScrollbar(buf)
	} else {
		t.grip.Drop()
	}
	// One band sits at the foot, under the blank rows that part it from the program's rows: the reading band, the search bar, the question
	// until it is answered, or how the program ended
	switch {
	case t.reading():
		// The reading band spans the columns the window's other bands span, so its caret lands where Cursor puts it
		line, _ := t.reader.Line(t.bandW(), th)
		t.paintText(buf, h-1, line)
	case t.searching:
		t.paintSearch(buf)
	case band > 0:
		notice := t.notice()
		for i, line := range notice {
			t.paintText(buf, h-len(notice)+i, line)
		}
	}
	if t.frame == nil || t.frame.Width() != w || t.frame.Height() != h {
		t.frame = uv.NewBuffer(w, h)
	}
	copyBuffer(t.frame, buf)
}

// columns returns the program's columns in a window w cells wide, short of the scrollbar's rail: the columns every pane gives its text.
func (t *Terminal) columns(w int) int { return paneLine(w) }

// Copies every cell of src into dst, both the same size
func copyBuffer(dst, src *uv.Buffer) {
	for y := range src.Lines {
		copy(dst.Lines[y], src.Lines[y])
	}
}

// clearOutside blanks every buffer cell outside the program's area, which is the first cols columns in the first rows rows, so the rail and
// the foot rows stay blank regardless of the program's lines.
func clearOutside(buf *uv.Buffer, cols, rows int) {
	for y, line := range buf.Lines {
		for x := range line {
			if y >= rows || x >= cols {
				line[x] = uv.EmptyCell
			}
		}
	}
}

// startText returns the rows shown before the shell is up, beside a spinner while it starts: the mark in the mark column and the words at
// space.Lead, wrapped under themselves to the pane's last text column.
func (t *Terminal) startText() []string {
	th := t.env.Theme
	mark, words := "", ""
	paint := func(s string) string { return render.Cool(s, th) }
	switch {
	case t.err != nil:
		alarm := lipgloss.NewStyle().Foreground(th.Alarm)
		mark, paint = th.Glyphs.Fail, func(s string) string { return alarm.Render(s) }
		words = alarm.Render(strings.TrimSuffix(lang.Error(t.err), ".")+". ") + render.Dim(lang.T("Press enter to restart the shell")+".", th)
	case t.program != "":
		words = render.Dim(lang.T("Starting %s", t.program), th)
	default:
		words = render.Dim(lang.T("Starting the shell"), th)
	}
	if mark == "" && t.starting {
		mark = render.Spinner(SpinFrame(t.startAt), th)
	}
	w := t.bandW()
	head := markLead(mark, paint)
	if w <= space.Lead {
		head = ""
	}
	lines := strings.Split(render.Wrap(words, max(w-ansi.StringWidth(head), 1)), "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = head + lines[i]
			continue
		}
		lines[i] = strings.Repeat(" ", ansi.StringWidth(head)) + lines[i]
	}
	return lines
}

// bandW returns the columns that a band at the foot spans, by the last paint's layout: the program's columns, which end short of the
// scrollbar's rail, so the rail's blank parts the band from the bar. A band's words end a blank short of its right end inside it.
func (t *Terminal) bandW() int { return max(t.columns(t.paneW), 1) }

// bandRows returns the rows at the foot that a band takes with the space.Gap blank rows that part it from the program's rows: one row for
// the reading band and the search bar, as many rows as their words wrap to for the question and for how the program ended, and none while
// no band shows.
func (t *Terminal) bandRows() int {
	switch {
	case t.reading(), t.searching:
		return 1 + space.Gap
	case t.ask != nil, t.sess != nil && (t.exit != nil || t.err != nil):
		return len(t.notice()) + space.Gap
	}
	return 0
}

// noticeKey is what a notice band is laid out for: the band's width, the look, the language, the question, how the program ended and
// whether the window closes on enter.
type noticeKey struct {
	w        int
	look     theme.ID
	language uint64
	ask      *question
	exit     *term.Exit
	err      string
	ended    bool
}

// noticeShot is a notice band's last layout and its key.
type noticeShot struct {
	ok   bool
	key  noticeKey
	rows []string
}

// notice returns the band rows with the window's question, or else the program's end, laid out again only after their words, the band's
// width, the look or the language changed.
func (t *Terminal) notice() []string {
	th := t.env.Theme
	key := noticeKey{w: t.bandW(), look: th.ID(), language: lang.Version(), ask: t.ask, exit: t.exit, ended: t.ended}
	if t.err != nil {
		key.err = lang.Error(t.err)
	}
	if t.notes.ok && t.notes.key == key {
		return t.notes.rows
	}
	base := lipgloss.NewStyle().Background(th.Steel)
	var rows []string
	if t.ask != nil {
		rows = t.band(base, "", base.Foreground(th.Over(th.Steel, th.Text)).Render(t.ask.Text), "")
	} else {
		rows = t.exitRows(base)
	}
	t.notes = noticeShot{ok: true, key: key, rows: rows}
	return rows
}

// bandRoom returns a band's layout at the band's width: the columns before its words, its mark column and the blank after it, and the
// columns its words take before the blank that ends it. A band too narrow for a column of words past space.Lead and that blank leaves its
// mark column out, and then its blank.
func (t *Terminal) bandRoom() (lead, room int) {
	w, edge := t.bandW(), space.Lead-space.Mark
	switch {
	case w-space.Lead-edge >= 1:
		return space.Lead, w - space.Lead - edge
	case w-edge >= 1:
		return 0, w - edge
	}
	return 0, w
}

// band lays out a band across the band's columns on its background: the mark in the mark column, the left words at space.Lead and the right
// words at the band's right, ending a blank short of its end, which mirrors the blank before the words, render.ColumnGap columns apart.
// Right words without room beside the left ones go on their own rows under them, and words too long for one row wrap under themselves.
// The words come styled on the background.
func (t *Terminal) band(base lipgloss.Style, mark, left, right string) []string {
	w := t.bandW()
	lead, room := t.bandRoom()
	head := ""
	if lead > 0 {
		head = mark + base.Render(strings.Repeat(" ", max(lead-ansi.StringWidth(mark), 1)))
	}
	fill := func(text string) string {
		return text + base.Render(strings.Repeat(" ", max(w-ansi.StringWidth(text), 0)))
	}
	wl, wr := ansi.StringWidth(left), ansi.StringWidth(right)
	if right == "" && wl <= room || right != "" && wl+render.ColumnGap+wr <= room {
		return []string{fill(head + left + base.Render(strings.Repeat(" ", max(room-wl-wr, 0))) + right)}
	}
	pad := base.Render(strings.Repeat(" ", lead))
	var rows []string
	for _, words := range []string{left, right} {
		if words == "" {
			continue
		}
		for _, part := range strings.Split(render.Wrap(words, room), "\n") {
			if len(rows) == 0 {
				rows = append(rows, fill(head+part))
				continue
			}
			rows = append(rows, fill(pad+part))
		}
	}
	return rows
}

// Turns the spinner while the program starts, the window drawn again only when its frame moved
func (t *Terminal) Animate(float64) bool {
	if !t.Awake() {
		return false
	}
	frame := SpinFrame(t.startAt)
	if frame == t.spun {
		return false
	}
	t.spun, t.dirty = frame, true
	return true
}

// Keeps the frames coming while the program starts, for the spinner
func (t *Terminal) Awake() bool { return t.starting && t.sess == nil }

// Plain words of how the program ended, for the notice the window leaves as it closes
func (t *Terminal) endedText() string {
	switch {
	case t.exit.Err != nil:
		return lang.Error(t.exit.Err)
	case t.exit.Signal != "":
		return t.exit.Signal
	}
	return lang.T("exit %d", t.exit.Code)
}

// exitRows returns the band naming how the shell ended, its mark in the mark column, and how to start it again at its right.
func (t *Terminal) exitRows(base lipgloss.Style) []string {
	th := t.env.Theme
	bad := base.Foreground(th.Over(th.Steel, th.Alarm))
	mark, state := bad.Render(th.Glyphs.Fail), ""
	switch {
	case t.err != nil:
		state = bad.Render(lang.Error(t.err))
	case t.exit == nil:
	case t.exit.Err != nil:
		state = bad.Render(lang.Error(t.exit.Err))
	case t.exit.Signal != "":
		state = bad.Render(t.exit.Signal)
	case t.exit.Code != 0:
		state = bad.Render(lang.T("exit %d", t.exit.Code))
	default:
		good := base.Foreground(th.Over(th.Steel, th.Alive))
		mark, state = good.Render(th.Glyphs.Success), good.Render(lang.T("exit %d", 0))
	}
	next := lang.T("Press enter to restart the shell")
	if t.ended {
		next = lang.T("Press enter to close")
	}
	return t.band(base, mark, state, base.Foreground(th.Over(th.Steel, th.TextDim)).Render(next))
}

// paintText writes styled text on one buffer row across the band's columns, from the left edge. The band lays its rows out to fit the
// band's width, and the drawing area only guards the buffer's edge.
func (t *Terminal) paintText(buf *uv.Buffer, y int, text string) {
	if y < 0 || y >= buf.Height() {
		return
	}
	uv.NewStyledString(unreturned(text)).Draw(cells{buf}, uv.Rect(0, y, min(t.bandW(), buf.Width()), 1))
}

// searchRoom returns the search query's columns and whether the match count shows beside the query: the band's room for words less the
// count and the render.ColumnGap columns before it, or the whole room with the count left out where the two do not fit.
func (t *Terminal) searchRoom() (int, bool) {
	_, room := t.bandRoom()
	if rest := room - render.ColumnGap - ansi.StringWidth(t.searchCount()); rest >= 1 {
		return rest, true
	}
	return room, false
}

// paintSearch draws the search bar at the foot: the search mark in the mark column, the query at space.Lead and the match count at the
// band's right.
func (t *Terminal) paintSearch(buf *uv.Buffer) {
	th := t.env.Theme
	base := lipgloss.NewStyle().Background(th.Steel)
	room, counted := t.searchRoom()
	query, _ := t.input().Line(room)
	count := ""
	if counted {
		count = base.Foreground(th.Over(th.Steel, th.TextDim)).Render(t.searchCount())
	}
	rows := t.band(base, base.Foreground(th.Over(th.Steel, th.Accent)).Render(th.Glyphs.Search), base.Foreground(th.Over(th.Steel, th.Text)).Render(query),
		count)
	t.paintText(buf, buf.Height()-1, rows[0])
}

// Match count with the current match number, or a note that nothing matches
func (t *Terminal) searchCount() string {
	if n := len(t.matches); n > 0 {
		return lang.Window().Number(t.current+1) + "/" + lang.Window().Number(n)
	}
	return lang.T("Nothing matches.")
}

// scrollbar returns the scrollbar beside the program's columns while the window keeps a scrollback, as tall as the window's content at the
// last paint. Its track has the scrollback and the program's rows with search matches ticked, its thumb shows the view, its caps show the
// scrollback's paging keys, and the part under the pointer lights. Every pane draws the same scrollbar.
func (t *Terminal) scrollbar() Scrollbar {
	e := t.sess.Emu
	n := e.ScrollbackLen()
	bar := t.grip.On(Scrollbar{Height: t.paneH, Total: n + t.h, Offset: n - t.scroll, Visible: t.h, Up: t.env.Keys.First("terminal.scroll.up"),
		Down: t.env.Keys.First("terminal.scroll.down")})
	first := e.Base() - uint64(n)
	for _, m := range t.matches {
		if m.Row >= first {
			bar.Hits = append(bar.Hits, int(m.Row-first))
		}
	}
	return bar
}

// barShown reports whether the scrollbar shows in the rail: the window keeps a scrollback above the program's screen, and the program is
// not on its alternate screen, which has no scrollback.
func (t *Terminal) barShown() bool {
	return t.sess != nil && t.paneW > t.w && !t.sess.Emu.AltScreen() && t.sess.Emu.ScrollbackLen() > 0
}

// onBar reports whether a content cell lies on the scrollbar's rail while it shows.
func (t *Terminal) onBar(x, y int) bool {
	return t.barShown() && x >= t.w && x < t.paneW && y >= 0 && y < t.paneH
}

// Grabs reports whether a press at the content cell grabs the scrollbar's thumb, which then follows the drag wherever the pointer goes.
func (t *Terminal) Grabs(x, y int) bool { return t.onBar(x, y) && t.scrollbar().OnTrack(y) }

// Hover lights the part of the scrollbar under the pointer and reports whether the lit part changed, which draws the window again.
func (t *Terminal) Hover(x, y int) bool {
	if t.sess == nil || !t.grip.Hover(t.scrollbar(), y, x >= 0 && t.onBar(x, y)) {
		return false
	}
	t.dirty = true
	return true
}

// paintScrollbar paints the scrollbar in the rail's last column. Its cells are drawn again only after the scrollbar, its lit part or the
// look changed.
func (t *Terminal) paintScrollbar(buf *uv.Buffer) {
	w, h := buf.Width(), buf.Height()
	if w <= t.w {
		return
	}
	bar, look := t.scrollbar(), lookOf(t.env.Theme)
	if b := &t.bars; !b.ok || b.look != look || !b.at.Same(bar) {
		b.ok, b.at, b.look, b.col = true, bar, look, bar.Column(t.env.Theme)
	}
	for y, cell := range t.bars.col {
		if y >= h {
			break
		}
		uv.NewStyledString(cell).Draw(cells{buf}, uv.Rect(w-1, y, 1, 1))
	}
}

// pressBar takes a left press on the scrollbar at row y: a cap pages the scrollback, and a press on the track grabs the thumb, which the
// drag then moves.
func (t *Terminal) pressBar(y int) {
	switch hit, top := t.grip.Press(t.scrollbar(), y); hit {
	case ScrollPageUp:
		t.scrollBy(max(t.h-1, 1))
	case ScrollPageDown:
		t.scrollBy(-max(t.h-1, 1))
	case ScrollJump:
		t.scrollTop(top)
	}
	t.dirty = true
}

// scrollTop moves the view so its first row is row top of the scrollback and the screen, counted from the oldest row kept.
func (t *Terminal) scrollTop(top int) {
	n := t.sess.Emu.ScrollbackLen()
	t.scroll = min(max(n-top, 0), n)
	t.dirty = true
}

// Screen as a string, for frames composed from text, made again only from a frame painted since the last
func (t *Terminal) View(w, h int) string {
	if t.textOK && t.textOf == t.paints && t.kept(w, h, lookOf(t.env.Theme)) {
		return t.text
	}
	buf := uv.NewBuffer(w, h)
	t.Paint(buf)
	t.text, t.textOf, t.textOK = buf.Render(), t.paints, true
	return t.text
}

// Cursor returns the shell's cursor, or the foot band's caret while a search query or a reading query is typed in the band, where the
// band's last paint drew the caret. It returns nil while the view is scrolled back or the shell ended.
func (t *Terminal) Cursor() *tea.Cursor {
	band, foot := t.bandW(), max(t.paneH-1, 0)
	if t.reading() {
		if caret := t.reader.Caret(band); caret >= 0 {
			return tea.NewCursor(min(caret, max(band-1, 0)), foot)
		}
		return nil
	}
	if t.searching {
		room, _ := t.searchRoom()
		lead, _ := t.bandRoom()
		_, caret := t.input().Line(room)
		return tea.NewCursor(min(lead+caret, max(band-1, 0)), foot)
	}
	if !t.live() || t.scroll > 0 {
		return nil
	}
	c := t.sess.Emu.Cursor()
	if !c.Visible || c.Y >= t.h || c.X >= t.w {
		return nil
	}
	out := tea.NewCursor(c.X, c.Y)
	out.Blink = c.Blink
	out.Color = t.env.Theme.Ice
	if c.Color != nil {
		out.Color = c.Color
	}
	switch c.Shape {
	case term.CursorUnderline:
		out.Shape = tea.CursorUnderline
	case term.CursorBar:
		out.Shape = tea.CursorBar
	}
	return out
}

// Status line parts: directory, progress from the output last taken, scroll position, lock and how the shell ended. The directory is
// shortened again only after it changed
func (t *Terminal) Status() string {
	th := t.env.Theme
	var parts []string
	if dir := t.Cwd(); dir != "" {
		if dir != t.shownOf {
			t.shown, t.shownOf = fsx.Tilde(dir), dir
		}
		parts = append(parts, t.shown)
	}
	if t.sess != nil && t.progress != 0 {
		parts = append(parts, lang.T("%s%%", lang.Window().Number(t.percent)))
	}
	if t.scroll > 0 {
		parts = append(parts, th.Glyphs.Up+" "+lang.Window().Number(t.scroll))
	}
	if t.locked {
		parts = append(parts, lang.T("locked"))
	}
	switch {
	case t.err != nil, t.exit != nil && t.exit.Err != nil:
		parts = append(parts, lang.T("failed"))
	case t.exit != nil:
		parts = append(parts, lang.T("exit %d", t.exit.Code))
	}
	return strings.Join(parts, " "+th.Glyphs.Sep+" ")
}

// Buttons for a question, reading mode, a selection in a running shell, or an ended shell. A running shell otherwise takes every key, so
// the list is empty
func (t *Terminal) Hints() []wm.Hint {
	switch {
	case t.ask != nil:
		return t.ask.hints()
	case t.reading():
		return t.reader.Hints()
	case t.live() && !t.searching && !t.locked && t.sel != nil:
		// The interrupt key copies the selection, so its button shows only while one exists
		return []wm.Hint{{Action: "interrupt", Label: lang.T("copy")}}
	case t.searching || t.live():
		return nil
	}
	return []wm.Hint{{Action: "terminal.restart"}, {Action: "interrupt", Label: lang.T("copy")}}
}

// Absolute row number of the first row still in the scrollback
func (t *Terminal) firstRow() uint64 {
	e := t.sess.Emu
	return e.Base() - uint64(e.ScrollbackLen())
}

// Total rows in the scrollback and on the screen
func (t *Terminal) ReadRows() int {
	if t.sess == nil {
		return 0
	}
	return t.sess.Emu.ScrollbackLen() + t.h
}

// Plain text of a row counted from the oldest one kept
func (t *Terminal) ReadRow(i int) string {
	if t.sess == nil {
		return ""
	}
	row := t.firstRow() + uint64(i)
	return t.sess.Emu.Text(term.Selection{Anchor: term.Pos{Row: row}, Head: term.Pos{Row: row, Col: max(t.w-1, 0)}, Mode: term.SelLines})
}

// Returns the row count and a function that reads any row counted from the oldest row kept. The window takes both on the UI loop at the
// same moment, and the function reads only through the emulator, so a search over a long scrollback runs away from the UI loop
func (t *Terminal) ReadAll() (int, func(i int) string) {
	if t.sess == nil {
		return 0, func(int) string { return "" }
	}
	e, first, last := t.sess.Emu, t.firstRow(), max(t.w-1, 0)
	return t.ReadRows(), func(i int) string {
		row := first + uint64(i)
		return e.Text(term.Selection{Anchor: term.Pos{Row: row}, Head: term.Pos{Row: row, Col: last}, Mode: term.SelLines})
	}
}

// First visible row counted from the oldest row kept, and the window height in rows
func (t *Terminal) ReadWindow() (int, int) {
	if t.sess == nil {
		return 0, t.h
	}
	return t.sess.Emu.ScrollbackLen() - t.scroll, t.h
}

// Scrolls so that the row is the first visible row, as far as the scrollback goes
func (t *Terminal) ReadScroll(top int) {
	if t.sess == nil {
		return
	}
	n := t.sess.Emu.ScrollbackLen()
	t.scroll, t.dirty = min(max(n-top, 0), n), true
}

// Finds the shell prompt row before or after a row, for shells that mark their prompts
func (t *Terminal) ReadPrompt(from, d int) (int, bool) {
	if t.sess == nil {
		return 0, false
	}
	first := t.firstRow()
	row, ok := t.sess.Emu.Prompt(first+uint64(max(from, 0)), d)
	if !ok || row < first {
		return 0, false
	}
	return int(row - first), true
}

// Returns the span of command output around a row, from the prompt at or before it up to the next prompt. Where shells mark no prompts the
// span is the row itself
func (t *Terminal) ReadBlock(row int) (int, int) {
	start, ok := t.ReadPrompt(row+1, -1)
	if !ok || start > row {
		return row, row + 1
	}
	end, ok := t.ReadPrompt(row, 1)
	if !ok || end <= row {
		end = t.ReadRows()
	}
	return start, end
}
