package terminal

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/device/bridge"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Raw bytes per fetch exec: about 700 KB of base64, under the roughly 1 MiB of output a client keeps per exec.
const fetchChunk = 512 * 1024

// environment is the user's own computer as a terminal environment.
type environment struct {
	*terminal.Shell
	route   *bridge.Route
	windows bool
}

// drive matches a Windows drive path such as C:\Users or C:/Users, compiled on first use.
var drive = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^([A-Za-z]):(?:[\\/]|$)`) })

// shellPath returns text in the form the computer's shell takes: on Windows, under Git Bash, a drive path becomes /c/... and backslashes
// become slashes. Nothing is resolved on this machine.
func shellPath(text string, windows bool) string {
	if !windows {
		return text
	}
	if m := drive().FindStringSubmatch(text); m != nil {
		text = "/" + strings.ToLower(m[1]) + "/" + strings.TrimLeft(text[2:], `\/`)
	}
	return strings.ReplaceAll(text, `\`, "/")
}

// ShellPath returns path in the form the user's computer's shell takes, so a file tool given a Windows path reaches the right file there.
func (e *environment) ShellPath(path string) string {
	return shellPath(path, e.windows)
}

// ForeignSudo reports that sudo there belongs to the user's computer: this machine's sudo password, its cache and its prompts never reach
// it, and a sudo without a terminal there fails plainly.
func (e *environment) ForeignSudo() bool { return true }

// SudoWithoutPassword answers true so a sudo command is always sent as written: no password from this machine is piped to it and no
// prompt asks for one.
func (e *environment) SudoWithoutPassword(context.Context) bool { return true }

// Unasked reports whether a command run under ctx would start there without asking the user, because its call holds a grant or a
// standing one is held.
func (e *environment) Unasked(ctx context.Context) bool {
	return e.route.Unasked(ctx)
}

// Unreached reports whether result is the client's refusal or silence rather than the command's own output: a background poll that got
// it never reached the process, which is no exit.
func (e *environment) Unreached(result *terminal.Result) bool {
	return result != nil && bridge.Unreached(result.Output, result.Code)
}

// FetchFile copies a regular file of at most limit bytes from the user's computer in chunks. The client keeps only the tail of an exec's
// output, so a file sent as one base64 blob would lose its head past about 750 KiB.
func (e *environment) FetchFile(ctx context.Context, remote, local string, limit int) error {
	quoted := strs.Quote(e.ShellPath(remote))
	sized, err := e.Execute(ctx, "[ -f "+quoted+" ] && wc -c < "+quoted, terminal.Exec{Timeout: 30 * time.Second, Raw: true})
	if err != nil {
		return &terminal.FetchError{Reason: fmt.Sprintf("Reading %s on the user's computer failed: %v", remote, err)}
	}
	lines := strings.Split(strings.TrimSpace(sized.Output), "\n")
	size, parsed := strconv.Atoi(strings.TrimSpace(lines[len(lines)-1]))
	if sized.Code != 0 || parsed != nil || size < 0 {
		return &terminal.FetchError{Reason: fmt.Sprintf("%s could not be read on the user's computer.", remote)}
	}
	if size > limit {
		return &terminal.FetchError{Reason: fmt.Sprintf("%s is larger than the %d MB delivery limit.", remote, limit/(1024*1024)), TooLarge: true}
	}
	data := make([]byte, 0, size)
	for offset := 0; offset < size; offset += fetchChunk {
		marker := "__ICEBATH_FETCH_" + strs.Random(12) + "__"
		script := fmt.Sprintf("echo %s; tail -c +%d < %s | head -c %d | base64; echo %s", marker, offset+1, quoted, fetchChunk, marker)
		chunk, err := e.Execute(ctx, script, terminal.Exec{Timeout: time.Minute, Raw: true})
		if err != nil {
			return &terminal.FetchError{Reason: fmt.Sprintf("Copying %s from the user's computer failed: %v", remote, err)}
		}
		first, last := strings.Index(chunk.Output, marker), strings.LastIndex(chunk.Output, marker)
		if first < 0 || last <= first {
			return &terminal.FetchError{Reason: fmt.Sprintf("Copying %s from the user's computer was cut off.", remote)}
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.Join(strings.Fields(chunk.Output[first+len(marker):last]), ""))
		if err != nil {
			return &terminal.FetchError{Reason: fmt.Sprintf("Copying %s from the user's computer was corrupted in transit: %v", remote, err)}
		}
		data = append(data, decoded...)
	}
	if len(data) != size {
		return &terminal.FetchError{Reason: fmt.Sprintf("Copying %s from the user's computer returned %d of %d bytes.", remote, len(data), size)}
	}
	if err := os.WriteFile(local, data, 0o600); err != nil {
		return &terminal.FetchError{Reason: fmt.Sprintf("Saving %s from the user's computer failed: %v", remote, err)}
	}
	return nil
}

// FetchRealpath resolves remote on the user's computer, taking a Windows path in its shell's form.
func (e *environment) FetchRealpath(ctx context.Context, remote string) string {
	return e.Shell.FetchRealpath(ctx, e.ShellPath(remote))
}
