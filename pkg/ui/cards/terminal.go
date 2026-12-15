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
	"github.com/nickheyer/icebath/v2/pkg/term/emu"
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

// Coalesce delay before painting arriving output so bursts render in a single frame.
const termFrame = 8 * time.Millisecond

// Minimum interval between consecutive output reads under sustained output so the UI loop processes one update per frame.
const termPace = time.Second / 30

// Debounce delay after window resize before forwarding dimensions and reflowing scrollback.
const resizeQuiet = 120 * time.Millisecond

// Multi-click window for extending a selection to a word or full row.
const clickSpan = 400 * time.Millisecond

// Initial terminal dimensions before the viewport size is known.
const (
	termCols = 80
	termRows = 24
)

// Terminal embeds an interactive PTY shell card, forwarding keys to the shell while allowing window-manager shortcuts.
type Terminal struct {
	env   *Env
	id    int
	sess  *emu.Session
	err   error
	dir   string
	title string
	// titles caches rendered title forms keyed by program title and UI locale.
	titles     []string
	titlesFor  string
	titlesLang uint64
	// Number of lines scrolled into scrollback (0 displays the live screen).
	scroll int
	// Wheel accumulator and velocity state for smooth scroll step scaling; nil until first scroll event.
	turns *wheel.Wheel
	// Total scrolled-out line count at the last frame to preserve scroll offset during live output.
	scrolled uint64
	sel      *emu.Selection
	drag     bool
	// grip tracks scrollbar hover/drag state; bars caches rendered scrollbar cells along with scrollbar config and theme look.
	grip Grip
	bars struct {
		ok   bool
		at   Scrollbar
		look look
		col  []string
	}
	// paneW and paneH cache last painted content size (program columns + rail, program rows + footer band and gap).
	paneW int
	paneH int
	// notes caches the last notice band layout (confirmation prompt or exit status).
	notes     noticeShot
	clicks    int
	clickAt   time.Time
	clickPos  emu.Pos
	focused   bool
	hostFocus bool
	locked    bool
	// led is true when the previous key forwarded by a locked terminal was the leader key.
	led bool
	// ask stores the active confirmation prompt on the footer row, or nil.
	ask       *question
	searching bool
	// Active search query text, using shared field editing bindings.
	query *field.Field
	// Sorted match rows, active match index, and top screen row at search time (rows above remain fixed).
	matches  []emu.Match
	current  int
	found    uint64
	exit     *term.Exit
	starting bool
	closed   bool
	// Launch start timestamp, last spinner frame, and target program name for the startup screen.
	startAt time.Time
	spun    int
	program string
	// Saved layout working directory for the next shell launch; falls back to the default directory if missing.
	saved string
	// Paint counter and timestamp of the last output batch; if no paint occurs between reads, reading pauses until redrawn.
	woke   uint64
	wokeAt time.Time
	parked bool
	// Last dimensions sent to the program and timestamp of the last resize (debounced when resizing continuously).
	cols, rows int
	sized      time.Time
	fitting    bool
	// Progress indicator state and percentage from the latest output (0 hides progress).
	progress, percent int
	// Shortened working directory for the status line and its full original path.
	shown, shownOf string
	// Command line queued to type once the shell becomes ready.
	pending string
	paste   bool
	w, h    int
	// Cached last frame displayed while the program maintains a synchronized update lock.
	frame *uv.Buffer
	// Theme ID last reported to the emulator for color queries.
	themed theme.ID
	// Shell command string to run instead of an interactive shell (empty for interactive).
	line string
	// Program and arguments executed directly without a shell (empty for shell or command line).
	argv []string
	// Optional callback invoked once when the process exits, closes early, or fails to start.
	OnEnd func(TerminalEnd) tea.Cmd
	ended bool
	// Lazy-initialized reader mode overlay over scrollback and screen buffer.
	reader *Reader
	// Paint revision, dirty flag, and last theme look used to avoid redundant screen redraws.
	paints uint64
	dirty  bool
	look   look
	// Cached string frame and paint counter for text-based View rendering.
	text   string
	textOf uint64
	textOK bool
	// Working directory read asynchronously with the last output batch; empty before first output.
	cwd string
	// Closed when another window adopts the card, which ends the waits for output and exit that the window before it started
	moved chan struct{}
}

// TermDone describes how a terminal process ended along with its captured screen and scrollback text.
type TerminalEnd struct {
	Output string
	Exit   *term.Exit
	// Startup error preventing process launch.
	Err error
	// Whether the terminal card closed while the process was still running.
	Closed bool
}

// termOutputMsg delivers PTY output and asynchronously read working directory to the UI loop.
type termWakeMsg struct {
	t *Terminal
	s *emu.Session
	// Shell working directory sampled asynchronously when output arrived.
	cwd string
}

func (m termWakeMsg) Addressee() wm.Card { return m.t }

// termExitMsg reports process exit status.
type termExitMsg struct {
	t    *Terminal
	s    *emu.Session
	exit term.Exit
}

func (m termExitMsg) Addressee() wm.Card { return m.t }

// termStartMsg delivers the launched PTY session or startup error.
type termStartMsg struct {
	t   *Terminal
	s   *emu.Session
	err error
	// Selected startup directory from a saved layout, or empty.
	dir string
	// Initial dimensions passed to the launched program.
	cols, rows int
}

func (m termStartMsg) Addressee() wm.Card { return m.t }

// termResizeMsg triggers a debounced resize check.
type termFitMsg struct {
	t *Terminal
}

func (m termFitMsg) Addressee() wm.Card { return m.t }

// termBusyMsg reports whether the window ran more than an idle shell on restart.
type termBusyMsg struct {
	t    *Terminal
	s    *emu.Session
	busy bool
}

func (m termBusyMsg) Addressee() wm.Card { return m.t }

// NewTerminal creates terminal id starting a shell in dir (or the agent shell directory if empty).
func NewTerminal(env *Env, id int, dir string) *Terminal {
	return &Terminal{env: env, id: id, dir: dir, moved: make(chan struct{})}
}

// NewTerminalCommand creates terminal id running a single command via the shell in dir, closing on exit.
func NewTerminalCommand(env *Env, id int, dir, line string) *Terminal {
	return &Terminal{env: env, id: id, dir: dir, line: strings.TrimSpace(line), moved: make(chan struct{})}
}

// NewTerminalProgram creates terminal id running an executable directly in dir, closing on exit 0 or remaining open on failure.
func NewTerminalArgv(env *Env, id int, dir string, argv []string) *Terminal {
	return &Terminal{env: env, id: id, dir: dir, argv: append([]string(nil), argv...), moved: make(chan struct{})}
}

// Keep program column ordering left-to-right even when the UI renders right-to-left.
func (t *Terminal) KeepsOrder() bool { return true }

// Title returns the terminal title: program title, command line, or terminal number.
func (t *Terminal) Title() string { return t.Titles()[0] }

// Titles returns candidate title strings from longest to shortest, cached until title or locale changes.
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

// Raw reports whether keystrokes pass straight to the running shell rather than being intercepted for search, read mode, or prompts.
func (t *Terminal) Raw() bool { return t.ask == nil && t.live() && !t.searching && !t.reading() }

// Reading reports whether read mode currently owns keyboard focus.
func (t *Terminal) reading() bool { return t.reader != nil && t.reader.Active() }

// Answers reports whether the terminal handles action; when locked, unbound keys still reach the shell.
func (t *Terminal) Answers(action string) bool {
	return !t.locked || !t.Raw() || action == "terminal.lock"
}

// CopySelection copies the read-mode or mouse selection, interrupts an active shell if nothing is selected, or copies an exited screen.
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

// SelectAll selects the entire screen and scrollback buffer.
func (t *Terminal) SelectAll() {
	t.selectAll()
	t.dirty = true
}

// Passes reports whether the window manager should intercept key (leader or bound Alt shortcut);
// when locked, all keys remain local so the key following leader can unlock.
func (t *Terminal) Passes(k tea.KeyPressMsg) bool {
	if t.locked {
		return false
	}
	if t.env.Keys.Leads(k) {
		return true
	}
	// Interrupt copies an active selection instead of interrupting the shell.
	if t.sel != nil && slices.Contains(t.env.Keys.Lookup([]string{keys.Global}, k), "interrupt") {
		return true
	}
	if k.Mod&(tea.ModAlt|tea.ModSuper|tea.ModHyper|tea.ModMeta) == 0 && !keys.OptionAlt(k) {
		return false
	}
	return len(t.env.Keys.Lookup([]string{keys.Global}, k)) > 0
}

// Contexts returns active keymap contexts, placing search bar contexts ahead of and behind terminal keys when searching.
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

// Running reports whether the shell process is active.
func (t *Terminal) live() bool { return t.sess != nil && t.exit == nil && t.err == nil }

// Init launches the terminal shell process. A card that came from another window with its shell running (Adopt) starts nothing: it
// takes in what the shell printed meanwhile and waits for its output and its exit again.
func (t *Terminal) Init() tea.Cmd {
	if !t.live() {
		return t.start()
	}
	t.parked, t.woke, t.wokeAt = false, t.paints, time.Time{}
	return tea.Batch(t.drain(), t.wait(t.sess, t.wokeAt), t.finish(t.sess))
}

// Carries reports whether the card holds a running interactive shell, which the window that replaces this one on a reconnect takes
// over. A shell that is still starting or has exited is started again from the saved layout, and a pane that runs one command is
// not part of that layout.
func (t *Terminal) Carries() bool {
	return t.live() && !t.closed && t.line == "" && len(t.argv) == 0
}

// Adopt binds the card and its running shell to env, the window that takes it over from the one that ended. The waits that window
// started end here, so none of them takes output this window waits for, and what belonged to that window is dropped: its focus, an
// open question, the reader, a resize it was settling and the frames it painted.
func (t *Terminal) Adopt(env *Env) {
	close(t.moved)
	t.moved = make(chan struct{})
	t.env = env
	if t.focused && t.live() {
		t.sess.Input(t.sess.Emu.Focus(false))
	}
	t.focused, t.led, t.ask, t.reader, t.drag, t.fitting = false, false, nil, nil, false, false
	t.frame, t.textOK, t.dirty = nil, false, true
}

// StateDir returns the directory to persist in saved layouts (current shell directory, or start directory while stopped).
type terminalState struct {
	Dir string `json:"dir,omitempty"`
}

// persistDir returns the working directory to save for restart; one-off command cards save nothing.
func (t *Terminal) State() any {
	if t.line != "" || len(t.argv) > 0 {
		return nil
	}
	return terminalState{Dir: t.Cwd()}
}

// SetStartDir sets a saved directory to try when launching the next shell.
func (t *Terminal) SetState(raw json.RawMessage) error {
	var st terminalState
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	t.saved = st.Dir
	return nil
}

// WorkDir returns the current shell working directory reported via OSC 7 or OS lookup, falling back to the start directory.
func (t *Terminal) Cwd() string {
	if t.sess != nil && t.cwd != "" {
		return t.cwd
	}
	return t.startDir()
}

// launchDir returns the target launch directory (saved directory if set, otherwise base directory).
func (t *Terminal) startDir() string {
	if t.saved != "" {
		return t.saved
	}
	return t.ownDir()
}

// baseDir returns the explicit terminal directory, agent shell directory, or project root.
func (t *Terminal) ownDir() string {
	if t.dir != "" {
		return t.dir
	}
	if t.env.WorkDir != nil {
		return t.env.WorkDir()
	}
	return t.env.Root
}

// termLaunch stores snapshot launch parameters read on the UI loop so background launch never touches UI state.
type launch struct {
	// Configured shell override (empty uses the default shell, resolved off the UI loop).
	shell term.Command
	line  string
	argv  []string
	// Target start directory and fallback directory when the primary path no longer exists.
	dir, fallback string
	// Extra environment variables and icebath version appended to the process environment.
	env     []string
	version string
}

// launchProps snapshots launch parameters on the UI loop before starting the process.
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

// startName returns the target program name for the startup screen, or empty while resolving the default shell.
func (l launch) name() string {
	switch {
	case len(l.argv) > 0:
		return filepath.Base(l.argv[0])
	case l.shell.Path != "":
		return filepath.Base(l.shell.Path)
	}
	return ""
}

// buildCommand constructs the exec.Cmd off the UI loop from launch snapshot parameters and resolves missing start directories.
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

// shellCommand builds an exec.Cmd to run command line cmd under shell using shell-specific execution flags.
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

// setting reads an app setting value, returning empty if Settings is nil.
func (t *Terminal) setting(key string) string {
	if t.env.Settings == nil {
		return ""
	}
	return t.env.Settings()[key]
}

// scrollbackRows returns configured scrollback lines or the default when unset or invalid.
func (t *Terminal) scrollback() int {
	if n, err := strconv.Atoi(t.setting(TerminalScrollback)); err == nil && n >= 0 {
		return n
	}
	return term.DefaultScrollback
}

// start launches the terminal process and resolves paths/environment off the UI loop while showing a startup spinner.
func (t *Terminal) start() tea.Cmd {
	if t.starting {
		return nil
	}
	l := t.plan()
	t.starting, t.startAt, t.spun, t.program, t.saved = true, time.Now(), 0, l.name(), ""
	th := t.env.Theme
	opts := emu.Options{Scrollback: t.scrollback(), Fg: th.Text, Bg: th.Surface, Cursor: th.Ice, Version: "icebath(" + t.env.Version + ")"}
	cols, rows := t.w, t.h
	if cols <= 0 || rows <= 0 {
		cols, rows = termCols, termRows
	}
	return func() tea.Msg {
		cmd := l.command()
		s, err := emu.Open(cmd, cols, rows, opts)
		msg := termStartMsg{t: t, s: s, err: err, cols: cols, rows: rows}
		if l.fallback != "" {
			msg.dir = cmd.Dir
		}
		return msg
	}
}

// restart terminates the current shell asynchronously and starts a new one in its directory.
func (t *Terminal) restart() tea.Cmd {
	if t.starting {
		return nil
	}
	old := t.sess
	if old != nil {
		// Prefer current shell directory over any previously saved layout directory.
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

// wait reads PTY output off the UI loop, coalescing bursts into one frame and rate-limiting sustained streams. It exits if another
// window adopts the card so the new owner handles output.
func (t *Terminal) wait(s *emu.Session, last time.Time) tea.Cmd {
	moved := t.moved
	return func() tea.Msg {
		select {
		case <-s.Wake():
		case <-s.Done():
			return nil
		case <-moved:
			return nil
		}
		time.Sleep(max(termFrame, termPace-time.Since(last)))
		return termWakeMsg{t: t, s: s, cwd: s.Cwd()}
	}
}

// finish waits for process termination off the UI loop even while the terminal is hidden, or until another window adopts the card.
func (t *Terminal) finish(s *emu.Session) tea.Cmd {
	moved := t.moved
	return func() tea.Msg {
		select {
		case <-s.Done():
		case <-moved:
			return nil
		}
		return termExitMsg{t: t, s: s, exit: s.Exit()}
	}
}

// unpark restarts output polling once an off-screen terminal is painted again.
func (t *Terminal) unpark() {
	t.parked = false
	if !t.live() {
		return
	}
	t.woke, t.wokeAt = t.paints, time.Now()
	t.env.run(tea.Batch(t.drain(), t.wait(t.sess, t.wokeAt)))
}

// finishText extracts final screen and scrollback text, joining soft wraps and trimming trailing blank rows.
func (t *Terminal) Output() string {
	if t.sess == nil {
		return ""
	}
	e := t.sess.Emu
	w, h := e.Size()
	first := e.First()
	last := e.Base() + uint64(max(h-1, 0))
	text := e.Text(emu.Selection{Anchor: emu.Pos{Row: first}, Head: emu.Pos{Row: last, Col: max(w-1, 0)}, Mode: emu.SelLines})
	return strings.TrimRight(text, " \n")
}

// finishOnce delivers the exit notification to onExit once.
func (t *Terminal) end(e TerminalEnd) tea.Cmd {
	if t.ended || t.OnEnd == nil {
		return nil
	}
	t.ended = true
	e.Output = t.Output()
	return t.OnEnd(e)
}

// SendLine queues line to execute in the shell, restarting it first if exited.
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

// Affects tracks whether a message alters terminal rendering; pointer motion marks dirty only when dragging a selection.
func (t *Terminal) count(msg tea.Msg) {
	switch msg.(type) {
	case termWakeMsg, wm.ActionMsg, SettingChangedMsg, keys.ChangedMsg, tea.KeyPressMsg, tea.PasteMsg, tea.ClipboardMsg, tea.MouseClickMsg,
		tea.MouseReleaseMsg, tea.MouseWheelMsg:
		t.dirty = true
	case termStartMsg, termExitMsg, wm.ClosedMsg, wm.EndedMsg:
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
		// Send queued line once the initial prompt arrives so it echoes cleanly after the prompt.
		if t.pending != "" {
			msg.s.Input([]byte(t.pending + "\r"))
			t.pending = ""
		}
		if t.exit != nil {
			return t, drained
		}
		// Pause reading output when no paint has occurred since the last batch until the next Paint resumes.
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
		// Clear active confirmation prompts and held leader state on focus loss.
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
	case wm.ClosedMsg, wm.EndedMsg:
		// The end is reported here, while the card is still in the window manager and its command is delivered, also for a shell that
		// is still starting: once the card is gone, nothing that arrives for it can be relied on to run a command. The shell that
		// finishes starting afterwards is closed by started. A window that ends closes the shell the same way: the shell would
		// otherwise run on unseen, in a process that may go on to open another window.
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
		if t.ask == nil && !t.reading() && !t.searching && t.live() {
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

// started adopts the launched PTY session or records and displays startup failure errors.
func (t *Terminal) started(msg termStartMsg) tea.Cmd {
	t.starting = false
	if msg.dir != "" {
		t.dir = msg.dir
	}
	if t.closed {
		// The card was closed while its shell was starting. The shell is closed right here, not in a returned command: this message
		// may reach a card that has left the window manager, where a command is only run by a caller that chooses to. The end was
		// reported when the card closed.
		t.err = msg.err
		if s := msg.s; s != nil {
			go s.Close()
		}
		return nil
	}
	if msg.err != nil {
		t.err = msg.err
		// Direct program cards report start errors via onExit instead of displaying a notice.
		if len(t.argv) > 0 && t.OnEnd != nil {
			return t.end(TerminalEnd{Err: msg.err})
		}
		return tea.Batch(t.end(TerminalEnd{Err: msg.err}), wm.Notify(lang.T("The shell did not start: %s", lang.Error(msg.err)), wm.Error))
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

// drain absorbs emulator updates under a single lock and adjusts scrollback offset as rows scroll off.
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
		case emu.EventBell:
			if !t.focused || !t.hostFocus {
				cmds = append(cmds, wm.RequestAttention(t, wm.Pulse))
			}
		case emu.EventTitle:
			t.title = ev.Text
		case emu.EventClipboard:
			if strings.ContainsAny(ev.Body, "cs") || ev.Body == "" {
				cmds = append(cmds, clip.Copy(ev.Text))
			}
			if strings.Contains(ev.Body, "p") {
				cmds = append(cmds, tea.SetPrimaryClipboard(ev.Text))
			}
		case emu.EventNotify:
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

// encodeKey converts a Bubble Tea key event into a terminal emulator key input.
func keyOf(k tea.Key, release bool) emu.Key {
	return emu.Key{Code: k.Code, Shifted: k.ShiftedCode, Base: k.BaseCode, Text: k.Text, Mod: uv.KeyMod(k.Mod), Repeat: k.IsRepeat, Release: release}
}

// handleKey routes key presses to the active search bar, running shell, or exited restart handler.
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
	// Forward the leader key while locked; the next lock key unlocks without reaching the shell.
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

// sendKey encodes and writes a key press to the shell.
func (t *Terminal) sendKey(msg tea.KeyPressMsg) {
	b := t.sess.Emu.Key(keyOf(tea.Key(msg), false))
	if len(b) == 0 {
		return
	}
	t.sess.Input(b)
	t.scroll = 0
	t.sel = nil
}

// handlePaste writes pasted text to the shell, wrapping with bracketed paste escapes when enabled.
func (t *Terminal) pasteText(text string) tea.Cmd {
	if !t.live() || text == "" {
		return nil
	}
	t.sess.Input(t.sess.Emu.Paste(text))
	t.scroll = 0
	return nil
}

// handleAction dispatches keymap actions.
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
		// Confirm before terminating a foreground command running inside the shell.
		if !t.live() {
			return t.restart()
		}
		// Direct-program cards always prompt before restart; idle shells restart immediately.
		s, program := t.sess, t.line != "" || len(t.argv) > 0
		return func() tea.Msg { return termBusyMsg{t: t, s: s, busy: program || s.Busy()} }
	}
	return nil
}

// restartAsked restarts an idle shell directly or opens a confirmation prompt for active processes.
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

// scrollBy scrolls the viewport n lines into scrollback (negative moves toward live screen).
func (t *Terminal) scrollBy(n int) {
	if t.sess == nil || t.sess.Emu.AltScreen() {
		t.scroll = 0
		return
	}
	t.scroll = min(max(t.scroll+n, 0), t.sess.Emu.ScrollbackLen())
}

// topRow returns the absolute row index at the top of the viewport.
func (t *Terminal) top() uint64 {
	return t.sess.Emu.Base() - uint64(t.scroll)
}

// scrollTo scrolls so row is at the top of the viewport.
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

// scrollPrompt jumps to the previous or next shell prompt row.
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

// selectAll selects the entire scrollback and screen.
func (t *Terminal) selectAll() {
	if t.sess == nil || t.h <= 0 || t.w <= 0 {
		return
	}
	e := t.sess.Emu
	first := e.First()
	last := e.Base() + uint64(t.h-1)
	t.sel = &emu.Selection{Anchor: emu.Pos{Row: first, Col: 0}, Head: emu.Pos{Row: last, Col: t.w - 1}, Mode: emu.SelLines}
}

// copySelection copies the current selection, or the full screen if nothing is selected.
func (t *Terminal) copy() tea.Cmd {
	if t.sess == nil || t.h <= 0 || t.w <= 0 {
		return nil
	}
	e := t.sess.Emu
	sel := t.sel
	if sel == nil {
		base := e.Base()
		sel = &emu.Selection{Anchor: emu.Pos{Row: base}, Head: emu.Pos{Row: base + uint64(t.h-1), Col: t.w - 1}, Mode: emu.SelLines}
	}
	text := e.Text(*sel)
	if strings.TrimSpace(text) == "" {
		return wm.Notify(lang.T("Nothing to copy."), wm.Info)
	}
	n := strings.Count(text, "\n") + 1
	return tea.Batch(clip.Copy(text), wm.Notify(lang.N(n, "Copied %d line.", "Copied %d lines.", n), wm.Success))
}

// posAt maps a viewport coordinate to an absolute cell position, clamping rail and footer cells inside the program area.
func (t *Terminal) posAt(x, y int) emu.Pos {
	return emu.Pos{Row: t.top() + uint64(min(max(y, 0), max(t.h-1, 0))), Col: min(max(x, 0), max(t.w-1, 0))}
}

// encodeMouse converts a Bubble Tea mouse event for the terminal emulator.
func mouseOf(mo tea.Mouse, kind emu.MouseKind) emu.Mouse {
	return emu.Mouse{X: mo.X, Y: mo.Y, Button: mo.Button, Mod: uv.KeyMod(mo.Mod), Kind: kind}
}

// forwardMouse forwards a mouse event to the program when mouse tracking is active.
func (t *Terminal) track(mo tea.Mouse, kind emu.MouseKind) bool {
	if !t.live() || t.scroll > 0 {
		return false
	}
	// Clamp rail and footer clicks to the boundary of the program grid.
	mo.X, mo.Y = min(mo.X, max(t.w-1, 0)), min(mo.Y, max(t.h-1, 0))
	b, ok := t.sess.Emu.Mouse(mouseOf(mo, kind))
	if ok {
		t.sess.Input(b)
	}
	return ok
}

// click handles mouse presses (scrollbar paging/thumb grab, selection start/word/line expansion, or paste).
func (t *Terminal) click(msg tea.MouseClickMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.sess == nil {
		return nil
	}
	if msg.Button == tea.MouseLeft && t.onBar(mo.X, mo.Y) {
		t.pressBar(mo.Y)
		return nil
	}
	if t.track(mo, emu.MousePress) {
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
	mode := emu.SelChars
	switch {
	case mo.Mod&tea.ModAlt != 0:
		mode = emu.SelBlock
	case t.clicks == 2:
		mode = emu.SelWords
	case t.clicks >= 3:
		mode = emu.SelLines
	}
	t.sel = &emu.Selection{Anchor: pos, Head: pos, Mode: mode}
	t.drag = true
	t.extend(pos)
	return nil
}

// dragSelection updates the selection endpoint, snapping both ends in word and line selection modes.
func (t *Terminal) extend(pos emu.Pos) {
	if t.sel == nil {
		return
	}
	e := t.sess.Emu
	s := t.sel
	s.Head = pos
	switch s.Mode {
	case emu.SelWords:
		af, at := e.WordAt(t.clickPos)
		hf, ht := e.WordAt(pos)
		if pos.Row < t.clickPos.Row || (pos.Row == t.clickPos.Row && pos.Col < t.clickPos.Col) {
			s.Anchor, s.Head = at, hf
		} else {
			s.Anchor, s.Head = af, ht
		}
	case emu.SelLines:
		af, at := e.LineAt(t.clickPos)
		hf, ht := e.LineAt(pos)
		if pos.Row < t.clickPos.Row {
			s.Anchor, s.Head = at, hf
		} else {
			s.Anchor, s.Head = af, ht
		}
	}
}

// motion updates a dragged scrollbar thumb, selection, or mouse-tracked program position.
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
	t.track(mo, emu.MouseMotion)
	return nil
}

// release ends a scrollbar drag or completes a selection, copying non-empty selections to the primary clipboard.
func (t *Terminal) release(msg tea.MouseReleaseMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.grip.Release() {
		t.dirty = true
		return nil
	}
	if !t.drag {
		t.track(mo, emu.MouseRelease)
		return nil
	}
	t.drag = false
	if t.sel != nil && t.sel.Anchor == t.sel.Head && t.sel.Mode == emu.SelChars {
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

// wheel scrolls the viewport, or forwards scroll events to mouse-tracking programs or alternate-screen arrows.
func (t *Terminal) wheel(msg tea.MouseWheelMsg) tea.Cmd {
	mo := tea.Mouse(msg)
	if t.sess == nil {
		return nil
	}
	// Wheel events over the scrollbar always scroll the viewport even when the program tracks the mouse.
	if !t.onBar(mo.X, mo.Y) && t.track(mo, emu.MouseWheel) {
		return nil
	}
	up := msg.Button == tea.MouseWheelUp
	if !up && msg.Button != tea.MouseWheelDown {
		return nil
	}
	// Scale scroll delta by configured scroll speed and velocity; hold modifier for single-row steps.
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
			b = append(b, t.sess.Emu.Key(emu.Key{Code: code})...)
		}
		t.sess.Input(b)
		return nil
	}
	t.scrollBy(-rows * dir)
	return nil
}

// searchAction handles search bar actions.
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

// searchInput lazily creates and returns the search query text input.
func (t *Terminal) input() *field.Field {
	if t.query == nil {
		t.query = field.New("")
	}
	return t.query
}

// searchQuery returns the active search query string, or empty if unset.
func (t *Terminal) searched() string {
	if t.query == nil {
		return ""
	}
	return t.query.Value()
}

// runSearch scans all rows for the query and optionally jumps to the match nearest the viewport.
func (t *Terminal) find(move bool) {
	if t.sess == nil || t.h <= 0 || t.w <= 0 || t.searched() == "" {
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

// refreshSearch incrementally updates search matches on new output while adjusting the current match index as older matches drop off.
func (t *Terminal) refind() {
	matches, gone, since := t.sess.Emu.Refind(t.searched(), t.matches, t.found)
	t.matches, t.found = matches, since
	t.current = min(max(t.current-gone, 0), max(len(t.matches)-1, 0))
}

// stepMatch moves to the next or previous search match with wrap-around.
func (t *Terminal) step(d int) {
	n := len(t.matches)
	if n == 0 {
		return
	}
	t.current = ((t.current+d)%n + n) % n
	t.reveal()
}

// revealMatch scrolls by the minimum amount needed to bring the current match into view.
func (t *Terminal) reveal() {
	if t.sess == nil || t.h <= 0 || t.current >= len(t.matches) {
		return
	}
	row := t.matches[t.current].Row
	top := t.top()
	if row >= top && row < top+uint64(t.h) {
		return
	}
	first := t.firstRow()
	if row < first {
		row = first
	}
	t.show(row - min(row-first, uint64(t.h/2)))
}

// Resize updates terminal dimensions, applying immediately after an idle window or debouncing during active drags to coalesce scrollback reflow.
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

// resizeTick re-checks whether a debounced resize has settled.
func (t *Terminal) settle(wait time.Duration) tea.Cmd {
	return tea.Tick(wait, func(time.Time) tea.Msg { return termFitMsg{t: t} })
}

// resize sends updated dimensions to the active PTY and resets layout caches.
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

// frameValid reports whether the last painted frame still matches current content, size, and theme.
func (t *Terminal) kept(w, h int, look look) bool {
	return !t.dirty && t.sess != nil && t.frame != nil && t.frame.Width() == w && t.frame.Height() == h && t.look == look
}

// Paint renders the terminal buffer, overlays (search, selection, scrollbar, footer band), and resumes paused output polling.
func (t *Terminal) Paint(buf *uv.Buffer) {
	w, h := buf.Width(), buf.Height()
	t.paneW, t.paneH = w, h
	// Reserve the right scrollbar rail and footer band rows outside the program grid so scrollbars never shift text.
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
		// Re-check held synchronized updates on the next paint and expire after timeout.
		t.dirty = true
		copyBuffer(buf, t.frame)
		return
	}
	var current *emu.Match
	if t.searched() != "" && t.current < len(t.matches) {
		m := t.matches[t.current]
		current = &m
	}
	e.Draw(buf, emu.View{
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
	// Render at most one footer band below the separator gap (reader mode, search, question, or exit notice).
	switch {
	case t.reading():
		// Align reader band columns with other bands so Cursor matches the rendered caret.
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

// columns returns program column width inside a pane of width w, reserving the scrollbar rail.
func (t *Terminal) columns(w int) int { return paneLine(w) }

// copyCells copies cells from src to dst of identical dimensions.
func copyBuffer(dst, src *uv.Buffer) {
	for y := range src.Lines {
		copy(dst.Lines[y], src.Lines[y])
	}
}

// clearOutside blanks buffer cells outside the program area (cols x rows) so rail and footer areas remain clean.
func clearOutside(buf *uv.Buffer, cols, rows int) {
	for y, line := range buf.Lines {
		for x := range line {
			if y >= rows || x >= cols {
				line[x] = uv.EmptyCell
			}
		}
	}
}

// startText builds the startup placeholder lines beside an active spinner.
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

// bandW returns the column span of a footer band based on the last painted width.
func (t *Terminal) bandW() int { return max(t.columns(t.paneW), 1) }

// bandRows returns the total height in rows of the active footer band plus its separator gap.
func (t *Terminal) bandRows() int {
	switch {
	case t.reading(), t.searching:
		return 1 + space.Gap
	case t.ask != nil, t.sess != nil && (t.exit != nil || t.err != nil):
		return len(t.notice()) + space.Gap
	}
	return 0
}

// noticeKey caches the inputs that affect notice band layout.
type noticeKey struct {
	w        int
	look     theme.ID
	language uint64
	ask      *question
	exit     *term.Exit
	err      string
	ended    bool
}

// noticeShot caches a notice band layout and its cache key.
type noticeShot struct {
	ok   bool
	key  noticeKey
	rows []string
}

// notice returns the cached footer band rows for the active confirmation prompt or exit status.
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

// bandRoom computes left offset, mark column, and text width inside a footer band of width w.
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

// band lays out a full-width footer band with a leading mark, left label, and right-aligned hint text.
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

// Animate advances the startup spinner when launching and requests redraw only on frame change.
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

// Awake reports whether the startup spinner is active.
func (t *Terminal) Awake() bool { return t.starting && t.sess == nil }

// exitNote returns a plain-text summary of how the process exited for close notices.
func (t *Terminal) endedText() string {
	switch {
	case t.exit.Err != nil:
		return lang.Error(t.exit.Err)
	case t.exit.Signal != "":
		return t.exit.Signal
	}
	return lang.T("exit %d", t.exit.Code)
}

// exitRows builds the footer notice band showing how the shell exited and the restart prompt.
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

// paintText renders styled text across a single footer band row, clipped to the band width.
func (t *Terminal) paintText(buf *uv.Buffer, y int, text string) {
	if y < 0 || y >= buf.Height() {
		return
	}
	uv.NewStyledString(unreturned(text)).Draw(cells{buf}, uv.Rect(0, y, min(t.bandW(), buf.Width()), 1))
}

// searchRoom returns the search query width and whether the match counter fits beside it.
func (t *Terminal) searchRoom() (int, bool) {
	_, room := t.bandRoom()
	if rest := room - render.ColumnGap - ansi.StringWidth(t.searchCount()); rest >= 1 {
		return rest, true
	}
	return room, false
}

// paintSearch renders the footer search bar with mark, query text, and right-aligned match count.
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

// searchStatus formats the active match index/total or no-match message.
func (t *Terminal) searchCount() string {
	if n := len(t.matches); n > 0 {
		return lang.Window().Number(t.current+1) + "/" + lang.Window().Number(n)
	}
	return lang.T("Nothing matches.")
}

// scrollbar builds the terminal scrollbar state for scrollback history, marking search matches on the track.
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

// barShown reports whether the scrollbar is displayed (non-empty scrollback and not on alternate screen).
func (t *Terminal) barShown() bool {
	return t.sess != nil && t.paneW > t.w && !t.sess.Emu.AltScreen() && t.sess.Emu.ScrollbackLen() > 0
}

// onBar reports whether (x, y) is on the scrollbar rail while displayed.
func (t *Terminal) onBar(x, y int) bool {
	return t.barShown() && x >= t.w && x < t.paneW && y >= 0 && y < t.paneH
}

// Grabs reports whether a press at (x, y) grabs the scrollbar thumb.
func (t *Terminal) Grabs(x, y int) bool { return t.onBar(x, y) && t.scrollbar().OnTrack(y) }

// Hover updates scrollbar hover state and reports whether the highlighted part changed.
func (t *Terminal) Hover(x, y int) bool {
	if t.sess == nil || !t.grip.Hover(t.scrollbar(), y, x >= 0 && t.onBar(x, y)) {
		return false
	}
	t.dirty = true
	return true
}

// paintScrollbar draws the scrollbar in the rail column, skipping redraws when scrollbar state and look are unchanged.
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

// pressBar handles scrollbar presses: caps page scrollback and tracks grab the thumb.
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

// scrollTop jumps so that row top (counted from oldest retained line) is at the top of the viewport.
func (t *Terminal) scrollTop(top int) {
	n := t.sess.Emu.ScrollbackLen()
	t.scroll = min(max(n-top, 0), n)
	t.dirty = true
}

// View renders the terminal screen as a string, reusing the cached frame until repainted.
func (t *Terminal) View(w, h int) string {
	if t.textOK && t.textOf == t.paints && t.kept(w, h, lookOf(t.env.Theme)) {
		return t.text
	}
	buf := uv.NewBuffer(w, h)
	t.Paint(buf)
	t.text, t.textOf, t.textOK = buf.Render(), t.paints, true
	return t.text
}

// Cursor returns the shell cursor or the active search/reader caret, or nil when scrolled back or exited.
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
	case emu.CursorUnderline:
		out.Shape = tea.CursorUnderline
	case emu.CursorBar:
		out.Shape = tea.CursorBar
	}
	return out
}

// StatusParts formats directory, progress, scroll position, lock state, and exit status for the status bar.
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

// Hints returns active action hints for prompts, reader mode, selections, or exited shells.
func (t *Terminal) Hints() []wm.Hint {
	switch {
	case t.ask != nil:
		return t.ask.hints()
	case t.reading():
		return t.reader.Hints()
	case t.live() && !t.searching && !t.locked && t.sel != nil:
		// Interrupt acts as copy only while a selection exists.
		return []wm.Hint{{Action: "interrupt", Label: lang.T("copy")}}
	case t.searching || t.live():
		return nil
	}
	return []wm.Hint{{Action: "terminal.restart"}, {Action: "interrupt", Label: lang.T("copy")}}
}

// ScrollBase returns the absolute index of the oldest retained scrollback line.
func (t *Terminal) firstRow() uint64 {
	return t.sess.Emu.First()
}

// ScrollLines returns the total number of scrollback and screen rows.
func (t *Terminal) ReadRows() int {
	if t.sess == nil {
		return 0
	}
	if t.h <= 0 {
		return t.sess.Emu.TotalRows()
	}
	return t.sess.Emu.ScrollbackLen() + t.h
}

// ScrollRow returns plain text for row i counted from the oldest retained line.
func (t *Terminal) ReadRow(i int) string {
	if t.sess == nil {
		return ""
	}
	row := t.firstRow() + uint64(i)
	return t.sess.Emu.Text(emu.Selection{Anchor: emu.Pos{Row: row}, Head: emu.Pos{Row: row, Col: max(t.w-1, 0)}, Mode: emu.SelLines})
}

// ScrollSnapshot atomically captures total row count and an emulator-locked row reader for off-UI search.
func (t *Terminal) ReadAll() (int, func(i int) string) {
	if t.sess == nil {
		return 0, func(int) string { return "" }
	}
	lines := t.sess.Emu.PlainLines()
	return len(lines), func(i int) string {
		if i < 0 || i >= len(lines) {
			return ""
		}
		return lines[i]
	}
}

// ScrollView returns the first visible row index (from oldest retained) and viewport height.
func (t *Terminal) ReadWindow() (int, int) {
	if t.sess == nil {
		return 0, t.h
	}
	return t.sess.Emu.ScrollbackLen() - t.scroll, t.h
}

// ScrollTo scrolls to row, clamped to scrollback bounds.
func (t *Terminal) ReadScroll(top int) {
	if t.sess == nil {
		return
	}
	n := t.sess.Emu.ScrollbackLen()
	t.scroll, t.dirty = min(max(n-top, 0), n), true
}

// ScrollPrompt finds the previous or next shell prompt row relative to row.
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

// ScrollCommand returns the command output span around row (from preceding prompt to the next prompt, or row itself if unmarked).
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
