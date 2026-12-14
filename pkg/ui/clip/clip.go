// Package clip reads and writes the terminal clipboard.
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

	"github.com/nickheyer/icebath/v2/pkg/clipimage"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// toolTimeout bounds how long a clipboard helper or tmux buffer load may run.
const toolTimeout = 2 * time.Second

// querySequence requests clipboard contents from the terminal via OSC 52.
const querySequence = "\x1b]52;c;?\x07"

// forcedSequence overrides automatic OSC 52 sequence emission when non-nil.
var forcedSequence atomic.Pointer[bool]

// ForceSequence forces or disables OSC 52 clipboard writes regardless of connection; nil restores auto-detection.
func ForceSequence(on *bool) { forcedSequence.Store(on) }

// sequenceCapable lists terminals with reliable OSC 52 support where running a helper tool concurrently causes a race.
var sequenceCapable = map[string]bool{"ghostty": true, "kitty": true, "wezterm": true, "windows-terminal": true, "vscode": true}

// WriteCmd defines a platform clipboard command taking text on stdin or via a PowerShell script.
type WriteCmd struct {
	Cmd   string
	Args  []string
	Stdin bool
}

// Start executes a clipboard command with optional stdin and reports whether it exited with status zero.
type Start func(ctx context.Context, cmd string, args []string, stdin *string) bool

// Lookup retrieves an environment variable, matching os.LookupEnv.
type Lookup func(string) (string, bool)

// desktop lists environment variables required to access desktop clipboards or tmux buffers.
var desktop = []string{"DISPLAY", "WAYLAND_DISPLAY", "XAUTHORITY", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "WSL_INTEROP", "WSL_DISTRO_NAME",
	"WSLENV", "TMUX", "TMUX_PANE", "TMUX_TMPDIR"}

// StartCommand runs a clipboard helper with desktop environment variables and optional stdin. The helper is looked up with
// clipimage.Find, so only a copy in a PATH folder nobody else can change ever runs.
func StartCommand(ctx context.Context, cmd string, args []string, stdin *string) bool {
	program, err := clipimage.Find(cmd)
	if err != nil {
		return false
	}
	c := proc.Helper(ctx, desktop, append([]string{program}, args...)...)
	if stdin != nil {
		c.Stdin = strings.NewReader(*stdin)
	}
	return c.Run() == nil
}

// PowershellWriteScript returns a PowerShell command that sets the clipboard from base64-encoded UTF-8 text.
func PowershellWriteScript(b64 string) string {
	return "Set-Clipboard -Value ([System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('" + b64 + "')))"
}

// WriteCommands returns platform clipboard write commands to attempt in priority order.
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

// WriteTextWith attempts each clipboard write command from WriteCommands until one succeeds.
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

// WriteText writes text to the host clipboard, timing out after toolTimeout.
func WriteText(ctx context.Context, text string) bool {
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	return WriteTextWith(ctx, text, runtime.GOOS, StartCommand, os.Getenv)
}

// get returns the value of name or an empty string if unset.
func (l Lookup) get(name string) string {
	v, _ := l(name)
	return v
}

// terminalName identifies the terminal program from environment variables, falling back to TERM.
func terminalName(env Lookup) string {
	term := env.get("TERM")
	lowTerm := strings.ToLower(term)
	switch {
	case env.get("CURSOR_TRACE_ID") != "":
		return "cursor"
	case lowTerm == "xterm-ghostty":
		return "ghostty"
	case strings.Contains(lowTerm, "kitty"):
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

// emitsSequence reports whether Copy sends an OSC 52 sequence (always over SSH, never inside multiplexers unless forced). Over SSH
// the local tools write the remote host's clipboard, so only the sequence reaches the terminal in front of the person.
func emitsSequence(env Lookup) bool {
	if on := forcedSequence.Load(); on != nil {
		return *on
	}
	return clipimage.Remote(env.get) || (env.get("TMUX") == "" && env.get("STY") == "")
}

// usesTool reports whether Copy invokes a local clipboard tool (skipped over SSH, always used in multiplexers or without OSC 52).
func usesTool(env Lookup) bool {
	switch {
	case clipimage.Remote(env.get):
		return false
	case env.get("TMUX") != "" || env.get("STY") != "":
		return true
	case !emitsSequence(env):
		return true
	}
	return !sequenceCapable[strings.ToLower(terminalName(env))]
}

// toolReachable reports whether a local clipboard tool can reach a display server or WSL clipboard.
func toolReachable(platform string, env Lookup) bool {
	if platform == "darwin" || platform == "windows" {
		return true
	}
	return env.get("DISPLAY") != "" || env.get("WAYLAND_DISPLAY") != "" || env.get("WSL_INTEROP") != "" || env.get("WSL_DISTRO_NAME") != ""
}

// tmuxLoad loads text into the tmux paste buffer for forwarding to attached terminals.
func tmuxLoad(ctx context.Context, text string, env Lookup, start Start) bool {
	if env.get("TMUX") == "" {
		return false
	}
	args := []string{"load-buffer", "-w", "-"}
	if strings.EqualFold(env.get("LC_TERMINAL"), "iTerm2") {
		args = []string{"load-buffer", "-"}
	}
	ctx, cancel := context.WithTimeout(ctx, toolTimeout)
	defer cancel()
	return start(ctx, "tmux", args, &text)
}

// tmuxPassthrough wraps seq for tmux passthrough, doubling internal escape bytes.
func tmuxPassthrough(seq string) string {
	return "\x1bPtmux;" + strings.ReplaceAll(seq, "\x1b", "\x1b\x1b") + "\x1b\\"
}

// wrapForMultiplexer wraps seq for tmux or screen passthrough, or returns seq unchanged.
func wrapForMultiplexer(seq string, env Lookup) string {
	switch {
	case env.get("TMUX") != "":
		return tmuxPassthrough(seq)
	case env.get("STY") != "":
		return "\x1bP" + seq + "\x1b\\"
	}
	return seq
}

// copyWith runs supported clipboard copy paths and returns any OSC 52 terminal sequence to emit.
func copyWith(ctx context.Context, text, platform string, env Lookup, start Start) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(text))
	if usesTool(env) && toolReachable(platform, env) {
		go func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), toolTimeout)
			defer cancel()
			WriteTextWith(ctx, text, platform, start, env.get)
		}()
	}
	tmuxLoad(ctx, text, env, start)
	if !emitsSequence(env) {
		return ""
	}
	seq := "\x1b]52;c;" + b64 + "\x07"
	if strings.EqualFold(terminalName(env), "kitty") {
		seq = "\x1b]52;c;" + b64 + "\x1b\\"
	}
	return wrapForMultiplexer(seq, env)
}

// Copy copies text to the clipboard using local tools, tmux, and OSC 52 as supported.
func Copy(text string) tea.Cmd {
	return func() tea.Msg {
		seq := copyWith(context.Background(), text, runtime.GOOS, os.LookupEnv, StartCommand)
		if seq == "" {
			return nil
		}
		return tea.RawMsg{Msg: seq}
	}
}

// Send writes text directly to the terminal clipboard via OSC 52, wrapped for tmux or screen if active.
func Send(text string) tea.Cmd {
	return tea.Raw(wrapForMultiplexer("\x1b]52;c;"+base64.StdEncoding.EncodeToString([]byte(text))+"\x07", os.LookupEnv))
}

// Query requests the terminal clipboard contents via OSC 52.
func Query() tea.Cmd {
	return tea.Raw(wrapForMultiplexer(querySequence, os.LookupEnv))
}
