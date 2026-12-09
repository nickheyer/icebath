// Package clip copies text to the clipboard for the user at the terminal and asks the terminal for its clipboard contents
package clip

import (
	"context"
	"encoding/base64"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// toolTimeout limits how long a clipboard tool or the tmux buffer load may run before a copy continues without it
const toolTimeout = 2 * time.Second

// querySequence asks the terminal for its clipboard. The terminal answers with a clipboard sequence that contains the text
const querySequence = "\x1b]52;c;?\x07"

// forcedSequence is the window setting that makes copies write, or skip, the terminal clipboard sequence regardless of the connection.
// When it is nil, the connection decides
var forcedSequence atomic.Pointer[bool]

// ForceSequence sets whether copies write the terminal clipboard sequence regardless of the connection. A nil value lets the connection
// decide
func ForceSequence(on *bool) { forcedSequence.Store(on) }

// sequenceCapable lists terminals with a reliable clipboard sequence. On these terminals, a clipboard tool running beside the sequence
// races the terminal write
var sequenceCapable = map[string]bool{"ghostty": true, "kitty": true, "WezTerm": true, "windows-terminal": true, "vscode": true}

// WriteCmd is one clipboard write command. It gets the text on stdin or through a PowerShell script argument
type WriteCmd struct {
	Cmd   string
	Args  []string
	Stdin bool
}

// Start runs a command with optional stdin and reports whether it exited with status zero. Clipboard writes go through it
type Start func(ctx context.Context, cmd string, args []string, stdin *string) bool

// Lookup reads an environment variable, with the same signature as os.LookupEnv
type Lookup func(string) (string, bool)

// desktop lists the variables that a clipboard writer needs to reach this machine's desktop, in addition to the variables every helper
// gets. It also lists the variables that tell tmux the server and pane for the buffer load, including a tmux server on a custom socket
var desktop = []string{"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WSL_INTEROP", "WSL_DISTRO_NAME",
	"WSLENV", "TMUX", "TMUX_PANE", "TMUX_TMPDIR"}

// StartCommand runs a clipboard writer with only the variables for this machine and its desktop, pipes stdin to the writer when stdin is
// not nil, and reports whether the writer exited with status zero
func StartCommand(ctx context.Context, cmd string, args []string, stdin *string) bool {
	c := proc.Helper(ctx, desktop, append([]string{cmd}, args...)...)
	if stdin != nil {
		c.Stdin = strings.NewReader(*stdin)
	}
	return c.Run() == nil
}

// PowershellWriteScript returns a PowerShell command that sets the clipboard from the base64 text in b64
func PowershellWriteScript(b64 string) string {
	return "Set-Clipboard -Value ([System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('" + b64 + "')))"
}

// WriteCommands returns the clipboard write commands to try, in order, for platform and env
func WriteCommands(platform string, env func(string) string) []WriteCmd {
	switch platform {
	case "darwin":
		return []WriteCmd{{Cmd: "pbcopy", Stdin: true}}
	case "windows":
		return []WriteCmd{{Cmd: "powershell", Args: []string{"-NoProfile", "-NonInteractive"}}}
	}
	var attempts []WriteCmd
	if env("WSL_INTEROP") != "" || env("WSL_DISTRO_NAME") != "" {
		attempts = append(attempts, WriteCmd{Cmd: "powershell.exe", Args: []string{"-NoProfile", "-NonInteractive"}})
	}
	if env("WAYLAND_DISPLAY") != "" {
		attempts = append(attempts, WriteCmd{Cmd: "wl-copy", Args: []string{"--type", "text/plain"}, Stdin: true})
	}
	return append(attempts,
		WriteCmd{Cmd: "xclip", Args: []string{"-selection", "clipboard", "-in"}, Stdin: true},
		WriteCmd{Cmd: "xsel", Args: []string{"--clipboard", "--input"}, Stdin: true})
}

// WriteTextWith writes text through the first clipboard command that succeeds, and returns false when every command fails
func WriteTextWith(ctx context.Context, text, platform string, start Start, env func(string) string) bool {
	for _, c := range WriteCommands(platform, env) {
		args := append([]string(nil), c.Args...)
		if c.Stdin {
			if start(ctx, c.Cmd, args, &text) {
				return true
			}
			continue
		}
		script := PowershellWriteScript(base64.StdEncoding.EncodeToString([]byte(text)))
		if start(ctx, c.Cmd, append(args, "-Command", script), nil) {
			return true
		}
	}
	return false
}

// WriteText writes text to the host clipboard. It gives up on the clipboard tools after toolTimeout, so a tool that never returns leaves
// nothing waiting on it
func WriteText(ctx context.Context, text string) bool {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	return WriteTextWith(ctx, text, runtime.GOOS, StartCommand, os.Getenv)
}

// get returns the value for the variable name, or an empty string when it is not set
func (l Lookup) get(name string) string {
	v, _ := l(name)
	return v
}

// terminalName identifies the terminal that runs this process from the environment, and falls back to TERM, which may be empty
func terminalName(env Lookup) string {
	term := env.get("TERM")
	switch {
	case env.get("CURSOR_TRACE_ID") != "":
		return "cursor"
	case term == "xterm-ghostty":
		return "ghostty"
	case strings.Contains(term, "kitty"):
		return "kitty"
	case env.get("TERM_PROGRAM") != "":
		return env.get("TERM_PROGRAM")
	case env.get("TMUX") != "":
		return "tmux"
	case env.get("STY") != "":
		return "screen"
	case env.get("KITTY_WINDOW_ID") != "":
		return "kitty"
	case env.get("WT_SESSION") != "":
		return "windows-terminal"
	}
	return term
}

// emitsSequence reports whether a copy writes the terminal clipboard sequence: always over SSH, and never inside a multiplexer on this
// machine, unless the settings force a choice
func emitsSequence(env Lookup) bool {
	if on := forcedSequence.Load(); on != nil {
		return *on
	}
	return env.get("SSH_CONNECTION") != "" || (env.get("TMUX") == "" && env.get("STY") == "")
}

// usesTool reports whether a copy also runs the local clipboard tool. Over SSH it never does, because the tool would fill the clipboard on
// the SSH host instead of the user's machine. Inside a multiplexer or without the clipboard sequence it always does, and otherwise only for
// a terminal outside sequenceCapable
func usesTool(env Lookup) bool {
	switch {
	case env.get("SSH_CONNECTION") != "":
		return false
	case env.get("TMUX") != "" || env.get("STY") != "":
		return true
	case !emitsSequence(env):
		return true
	}
	return !sequenceCapable[terminalName(env)]
}

// toolReachable reports whether a clipboard tool can reach a clipboard here. On Linux without a display server or WSL, no clipboard is
// reachable
func toolReachable(platform string, env Lookup) bool {
	if platform == "darwin" || platform == "windows" {
		return true
	}
	return env.get("DISPLAY") != "" || env.get("WAYLAND_DISPLAY") != "" || env.get("WSL_INTEROP") != "" || env.get("WSL_DISTRO_NAME") != ""
}

// tmuxLoad loads text into the tmux paste buffer. tmux passes the buffer on to its attached terminal when the tmux clipboard option allows
// it
func tmuxLoad(ctx context.Context, text string, env Lookup, start Start) bool {
	if env.get("TMUX") == "" {
		return false
	}
	args := []string{"load-buffer", "-w", "-"}
	if env.get("LC_TERMINAL") == "iTerm2" {
		args = []string{"load-buffer", "-"}
	}
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	return start(ctx, "tmux", args, &text)
}

// tmuxPassthrough wraps seq so tmux passes it to the outer terminal, and doubles each escape in seq
func tmuxPassthrough(seq string) string {
	return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
}

// wrapForMultiplexer wraps seq for the multiplexer around this process, and returns seq unchanged outside tmux and screen
func wrapForMultiplexer(seq string, env Lookup) string {
	switch {
	case env.get("TMUX") != "":
		return tmuxPassthrough(seq)
	case env.get("STY") != "":
		return "\x1bP" + seq + "\x1b\\"
	}
	return seq
}

// copyWith runs every copy path that this environment supports and returns the bytes to write to the terminal, or an empty string when the
// clipboard sequence is not sent
func copyWith(ctx context.Context, text, platform string, env Lookup, start Start) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(text))
	if usesTool(env) && toolReachable(platform, env) {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), toolTimeout)
			defer cancel()
			WriteTextWith(ctx, text, platform, start, env.get)
		}()
	}
	loaded := tmuxLoad(ctx, text, env, start)
	switch {
	case !emitsSequence(env):
		return ""
	case loaded:
		return tmuxPassthrough("\x1b]52;c;" + b64 + "\x07")
	case terminalName(env) == "kitty":
		return "\x1b]52;c;" + b64 + "\x1b\\"
	}
	return "\x1b]52;c;" + b64 + "\x07"
}

// Copy copies text for the user at the terminal. It uses the local clipboard tool when that clipboard belongs to the user, the tmux buffer
// inside tmux, and the terminal clipboard sequence
func Copy(text string) tea.Cmd {
	return func() tea.Msg {
		seq := copyWith(context.Background(), text, runtime.GOOS, os.LookupEnv, StartCommand)
		if seq == "" {
			return nil
		}
		return tea.RawMsg{Msg: seq}
	}
}

// Send sends text only to the terminal clipboard, through the multiplexer when the process runs inside tmux or screen
func Send(text string) tea.Cmd {
	return tea.Raw(wrapForMultiplexer("\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(text))+"\x07", os.LookupEnv))
}

// Query asks the terminal for its clipboard. The answer arrives as a clipboard message
func Query() tea.Cmd {
	return tea.Raw(wrapForMultiplexer(querySequence, os.LookupEnv))
}
