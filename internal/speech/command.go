package speech

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// TimeoutError is returned when a user-configured command produces no output within Timeout.
type TimeoutError struct {
	Command string
	Timeout time.Duration
}

// Format seconds with a decimal point (keeping .0 for whole numbers).
func (e *TimeoutError) Error() string {
	seconds := strconv.FormatFloat(e.Timeout.Seconds(), 'f', -1, 64)
	if !strings.Contains(seconds, ".") {
		seconds += ".0"
	}
	return fmt.Sprintf("Command '%s' timed out after %s seconds", e.Command, seconds)
}

// ExitError is returned when a user-configured command exits with a non-zero status.
type ExitError struct {
	Command        string
	Code           int
	Stdout, Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("Command '%s' returned non-zero exit status %d.", e.Command, e.Code)
}

// Detail formats captured stderr and stdout, or returns "no command output" if both are empty.
func (e *ExitError) Detail() string {
	var parts []string
	for _, s := range [][2]string{{"stderr", e.Stderr}, {"stdout", e.Stdout}} {
		if strings.TrimSpace(s[1]) != "" {
			parts = append(parts, s[0]+": "+strings.TrimSpace(s[1]))
		}
	}
	if len(parts) == 0 {
		return "no command output"
	}
	return strings.Join(parts, "; ")
}

// quoteAt returns the active quote character (' or ") at byte offset position, or empty if unquoted.
func quoteAt(template string, position int) string {
	return quoteAtFor(template, position, runtime.GOOS == "windows")
}

// quoteAtFor returns the active quote character at byte offset position for either Windows cmd.exe or a POSIX shell.
func quoteAtFor(template string, position int, windows bool) string {
	if windows {
		quote := ""
		for i := 0; i < position && i < len(template); i++ {
			if template[i] == '"' {
				if quote == `"` {
					quote = ""
				} else {
					quote = `"`
				}
			}
		}
		return quote
	}
	quote, escaped := "", false
	for i := 0; i < position && i < len(template); i++ {
		c := template[i]
		switch {
		case quote == "'":
			if c == '\'' {
				quote = ""
			}
		case quote == `"`:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				quote = ""
			}
		case c == '\'' || c == '"':
			quote = string(c)
		case c == '\\':
			i++
		}
	}
	return quote
}

// doubleTrailingSlashes doubles any trailing backslashes in s so a following closing quote is not escaped in CommandLineToArgvW.
func doubleTrailingSlashes(s string) string {
	n := len(s)
	for n > 0 && s[n-1] == '\\' {
		n--
	}
	if trailing := len(s) - n; trailing > 0 {
		return s + strings.Repeat(`\`, trailing)
	}
	return s
}

// windowsCmdQuote escapes s for safe interpolation into a Windows cmd.exe command line.
func windowsCmdQuote(s, quote string, closingQuoteFollows bool) string {
	clean := strings.NewReplacer("\r", "", "\n", "", "\x00", "").Replace(s)
	escaped := strings.NewReplacer("%", "%%", `"`, `""`).Replace(clean)
	if quote == `"` {
		if closingQuoteFollows {
			return doubleTrailingSlashes(escaped)
		}
		return escaped
	}
	if clean != "" && !strings.ContainsAny(clean, " \t\v\"&|<>()^%!;=,") {
		return clean
	}
	return `"` + doubleTrailingSlashes(escaped) + `"`
}

// quoteValue escapes value for placement inside quote, or quotes it for the platform shell if unquoted.
func quoteValue(value, quote string) string {
	return quoteValueFor(value, quote, false, runtime.GOOS == "windows")
}

func quoteValueFor(value, quote string, closingQuoteFollows, windows bool) string {
	if windows {
		return windowsCmdQuote(value, quote, closingQuoteFollows)
	}
	switch quote {
	case "'":
		return strings.ReplaceAll(value, "'", `'\''`)
	case `"`:
		return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "$", `\$`, "`", "\\`").Replace(value)
	}
	return strs.Quote(value)
}

// Render substitutes {name} and {{name}} placeholders with shell-quoted values,
// preserving ${name} env vars and unescaping remaining doubled braces.
func Render(template string, values map[string]string) string {
	return renderForOS(template, values, runtime.GOOS)
}

func renderForOS(template string, values map[string]string, goos string) string {
	if len(values) == 0 {
		return strings.ReplaceAll(strings.ReplaceAll(template, "{{", "{"), "}}", "}")
	}
	windows := goos == "windows"
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, regexp.QuoteMeta(name))
	}
	slices.Sort(names)
	alternatives := strings.Join(names, "|")
	re := regexp2.MustCompile(`(?<!\$)(?:\{\{(?<double>`+alternatives+`)\}\}|\{(?<single>`+alternatives+`)\})`, regexp2.None)
	runes := []rune(template)
	var out strings.Builder
	var tokens [][2]string
	last := 0
	m, _ := re.FindStringMatch(template)
	for m != nil {
		name := m.GroupByName("double").String()
		if name == "" {
			name = m.GroupByName("single").String()
		}
		endRune := m.RuneIndex + m.RuneLength
		closingQuote := endRune < len(runes) && runes[endRune] == '"'
		quote := quoteAtFor(template, len(string(runes[:m.RuneIndex])), windows)
		token := fmt.Sprintf("__ICEBATH_CMD_PLACEHOLDER_%d__", len(tokens))
		tokens = append(tokens, [2]string{token, quoteValueFor(values[name], quote, closingQuote, windows)})
		out.WriteString(string(runes[last:m.RuneIndex]))
		out.WriteString(token)
		last = endRune
		m, _ = re.FindNextMatch(m)
	}
	out.WriteString(string(runes[last:]))
	rendered := strings.ReplaceAll(strings.ReplaceAll(out.String(), "{{", "{"), "}}", "}")
	for _, t := range tokens {
		rendered = strings.ReplaceAll(rendered, t[0], t[1])
	}
	return rendered
}

// renderShellForOS binds each matched placeholder to a dedicated __ICEBATH_ARG_N environment variable
// and substitutes an expansion reference for the target OS shell.
func renderShellForOS(template string, values map[string]string, goos string) (string, map[string]string) {
	if len(values) == 0 {
		return strings.ReplaceAll(strings.ReplaceAll(template, "{{", "{"), "}}", "}"), nil
	}
	windows := goos == "windows"
	names := make([]string, 0, len(values))
	for name := range values {
		names = append(names, regexp.QuoteMeta(name))
	}
	slices.Sort(names)
	alternatives := strings.Join(names, "|")
	re := regexp2.MustCompile(`(?<!\$)(?:\{\{(?<double>`+alternatives+`)\}\}|\{(?<single>`+alternatives+`)\})`, regexp2.None)
	runes := []rune(template)
	var out strings.Builder
	var tokens [][2]string
	env := map[string]string{}
	last := 0
	m, _ := re.FindStringMatch(template)
	for m != nil {
		name := m.GroupByName("double").String()
		if name == "" {
			name = m.GroupByName("single").String()
		}
		idx := len(tokens)
		envName := fmt.Sprintf("__ICEBATH_ARG_%d", idx)
		endRune := m.RuneIndex + m.RuneLength
		closingQuote := endRune < len(runes) && runes[endRune] == '"'
		quote := quoteAtFor(template, len(string(runes[:m.RuneIndex])), windows)
		var ref string
		if windows {
			val := strings.NewReplacer("\r", "", "\n", "", "\x00", "", `"`, `""`).Replace(values[name])
			if quote != `"` || closingQuote {
				val = doubleTrailingSlashes(val)
			}
			env[envName] = val
			if quote == `"` {
				ref = "%" + envName + "%"
			} else {
				ref = `"%` + envName + `%"`
			}
		} else {
			env[envName] = values[name]
			switch quote {
			case `"`:
				ref = "$" + envName
			case "'":
				ref = `'"$` + envName + `"'`
			default:
				ref = `"$` + envName + `"`
			}
		}
		token := fmt.Sprintf("__ICEBATH_CMD_PLACEHOLDER_%d__", idx)
		tokens = append(tokens, [2]string{token, ref})
		out.WriteString(string(runes[last:m.RuneIndex]))
		out.WriteString(token)
		last = endRune
		m, _ = re.FindNextMatch(m)
	}
	out.WriteString(string(runes[last:]))
	rendered := strings.ReplaceAll(strings.ReplaceAll(out.String(), "{{", "{"), "}}", "}")
	for _, t := range tokens {
		rendered = strings.ReplaceAll(rendered, t[0], t[1])
	}
	return rendered, env
}

// shell builds an exec.Cmd that runs command through the platform shell.
func shell(command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		cmd := exec.Command(cmp.Or(os.Getenv("COMSPEC"), "cmd.exe"))
		cmd.SysProcAttr = commandLine("/d /s /c \"" + command + "\"")
		return cmd
	}
	return exec.Command(proc.Shell(), "-c", command)
}

// output buffers command output and signals poke whenever new bytes arrive.
type output struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	poke chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	o.buf.Write(p)
	o.mu.Unlock()
	select {
	case o.poke <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (o *output) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.ToValidUTF8(o.buf.String(), "�")
}

// ShellTemplate binds template placeholders via process environment variables and runs the command through Shell.
func (j *Job) ShellTemplate(ctx context.Context, template string, values map[string]string, timeout time.Duration, passthrough []string, purpose string) (string, string, error) {
	command, argEnv := renderShellForOS(template, values, runtime.GOOS)
	return j.runShell(ctx, command, argEnv, timeout, passthrough, purpose)
}

// Shell runs command in a tracked process group with filtered credentials and passthrough env vars,
// killing the process tree if idle past timeout.
func (j *Job) Shell(ctx context.Context, command string, timeout time.Duration, passthrough []string, purpose string) (string, string, error) {
	return j.runShell(ctx, command, nil, timeout, passthrough, purpose)
}

func (j *Job) runShell(ctx context.Context, command string, argEnv map[string]string, timeout time.Duration, passthrough []string, purpose string) (string, string, error) {
	// A profile a plugin runs elsewhere starts none of the commands its config names on this host.
	if away := j.Config.Away(); away != nil {
		return "", "", errors.New(away.Error())
	}
	extra := map[string]string{}
	for _, name := range passthrough {
		if value, ok := j.Config.LookupEnv(name); ok {
			extra[name] = value
		}
	}
	for k, v := range argEnv {
		extra[k] = v
	}
	cmd := shell(command)
	cmd.Env = proc.Environ(j.Speech.terminal.ChildEnv(j.Config, extra))
	poke := make(chan struct{}, 1)
	stdout, stderr := &output{poke: poke}, &output{poke: poke}
	cmd.Stdout, cmd.Stderr, cmd.Stdin = stdout, stderr, nil
	cmd.WaitDelay = 10 * time.Second
	terminal.NewSession(cmd)
	proc.HideWindow(cmd)
	if err := cmd.Start(); err != nil {
		return "", "", err
	}
	p := terminal.Watch(cmd)
	p.Own(j.Speech.terminal.Supervisor)
	defer p.Release()
	terminal.RegisterChild(j.Config, p.Pid(), purpose)
	done := make(chan struct{})
	go func() {
		p.Wait(0)
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-done:
			code, _ := p.Poll()
			if code != 0 {
				return stdout.text(), stderr.text(), &ExitError{Command: command, Code: code, Stdout: stdout.text(), Stderr: stderr.text()}
			}
			return stdout.text(), stderr.text(), nil
		case <-poke:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(timeout)
		case <-timer.C:
			p.KillTree()
			<-done
			return stdout.text(), stderr.text(), &TimeoutError{Command: command, Timeout: timeout}
		case <-ctx.Done():
			p.KillTree()
			<-done
			return stdout.text(), stderr.text(), ctx.Err()
		}
	}
}
