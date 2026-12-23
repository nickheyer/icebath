package speech

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// TimeoutError is returned when a user-configured command exceeds its idle or total time limit.
type TimeoutError struct {
	Command string
	Timeout time.Duration
	Total   bool
}

// Error formats TimeoutError with seconds keeping a decimal point (including .0 for whole numbers).
func (e *TimeoutError) Error() string {
	seconds := strconv.FormatFloat(e.Timeout.Seconds(), 'f', -1, 64)
	if !strings.Contains(seconds, ".") {
		seconds += ".0"
	}
	if e.Total {
		return fmt.Sprintf("Command '%s' timed out after %s seconds total.", e.Command, seconds)
	}
	return fmt.Sprintf("Command '%s' timed out after %s seconds without output.", e.Command, seconds)
}

// ExitError is returned when a user-configured command exits with a non-zero status or exceeds its output limit.
type ExitError struct {
	Command        string
	Code           int
	Stdout, Stderr string
	Reason         string
}

func (e *ExitError) Error() string {
	if reason := strings.TrimSpace(e.Reason); reason != "" {
		return fmt.Sprintf("Command '%s' stopped: %s.", e.Command, strings.TrimSuffix(reason, "."))
	}
	return fmt.Sprintf("Command '%s' returned non-zero exit status %d.", e.Command, e.Code)
}

// Detail formats captured stderr and stdout, or returns Reason when the command was stopped for a limit violation.
func (e *ExitError) Detail() string {
	if reason := strings.TrimSpace(e.Reason); reason != "" {
		if stderr := strings.TrimSpace(e.Stderr); stderr != "" {
			return strings.Join([]string{reason, "stderr: " + stderr}, "; ")
		}
		return reason
	}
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

// Command templates reference values as {name} or {{name}}. Values are never interpolated directly into the command line:
// each placeholder is bound to an environment variable and replaced with the shell's expansion syntax for its quoting context.
// Every value is also exported under a stable ICEBATH_<NAME> variable (such as ICEBATH_INPUT_PATH) so scripts invoked via
// nested interpreters (sh -c, bash -c, powershell -Command) can read it safely without reparsing the value as code.

// place describes how a POSIX shell parses text at a given byte offset in a command line.
type place int

const (
	// placeBare is unquoted command text where an unquoted expansion undergoes word splitting.
	placeBare place = iota
	// placeDouble is inside double quotes, an arithmetic expansion, or an expanding here-document body.
	placeDouble
	// placeSingle is inside single quotes.
	placeSingle
	// placeLiteral is inside a here-document with a quoted delimiter, where the shell does not expand variables.
	placeLiteral
	// placeAnsi is inside $'...', where backslash escapes are processed until the closing quote.
	placeAnsi
)

// frame is an open syntactic construct on a POSIX command line.
type frame byte

const (
	frameTop     frame = iota // top-level command line
	frameDouble               // "..."
	frameSingle               // '...'
	frameCommand              // $( ... )
	frameParen                // ( ... ) inside a command
	frameTick                 // ` ... `
	frameBrace                // ${ ... }
	frameArith                // $(( ... ))
	frameDoc                  // expanding here-document body
	frameDocRaw               // here-document body with a quoted delimiter
	frameAnsi                 // $'...'
)

// hereDoc is a here-document announced by << on a line: the word that ends its body, whether leading tabs are stripped (<<-), and
// whether the word was quoted, which makes the body literal.
type hereDoc struct {
	word      string
	tabs, raw bool
}

// readHereDoc reads the delimiter that follows << at the start of rest, and returns it with the bytes it took.
func readHereDoc(rest string) (hereDoc, int) {
	var doc hereDoc
	i := 0
	if i < len(rest) && rest[i] == '-' {
		doc.tabs = true
		i++
	}
	for i < len(rest) && (rest[i] == ' ' || rest[i] == '\t') {
		i++
	}
	var word strings.Builder
	for i < len(rest) {
		c := rest[i]
		switch {
		case c == '\'' || c == '"':
			doc.raw = true
			end := strings.IndexByte(rest[i+1:], c)
			if end < 0 {
				word.WriteString(rest[i+1:])
				return hereDoc{word: word.String(), tabs: doc.tabs, raw: true}, len(rest)
			}
			word.WriteString(rest[i+1 : i+1+end])
			i += end + 2
			continue
		case c == '\\' && i+1 < len(rest):
			doc.raw = true
			word.WriteByte(rest[i+1])
			i += 2
			continue
		case strings.IndexByte(" \t\n;&|<>()", c) >= 0:
			doc.word = word.String()
			return doc, i
		}
		word.WriteByte(c)
		i++
	}
	doc.word = word.String()
	return doc, i
}

// posixPlace reports how a POSIX shell parses text at byte offset position in template, tracking quotes, command and arithmetic
// substitutions, parameter expansions, comments, and here-documents. For example, a placeholder inside $( ) within double quotes
// starts a nested command context where an unquoted expansion undergoes word splitting.
func posixPlace(template string, position int) place {
	stack := []frame{frameTop}
	var pending, reading []hereDoc
	top := func() frame { return stack[len(stack)-1] }
	push := func(f frame) { stack = append(stack, f) }
	pop := func() {
		if len(stack) > 1 {
			stack = stack[:len(stack)-1]
		}
	}
	body := func(doc hereDoc) frame {
		if doc.raw {
			return frameDocRaw
		}
		return frameDoc
	}
	// quoted reports whether the nearest construct that decides quoting is a double-quoted one, where a single quote is a plain
	// character.
	quoted := func() bool {
		for n := len(stack) - 1; n >= 0; n-- {
			switch stack[n] {
			case frameBrace, frameArith:
				continue
			case frameDouble, frameDoc:
				return true
			}
			return false
		}
		return false
	}
	// dollar opens what the $ at i starts and returns the bytes it took.
	dollar := func(i int) int {
		switch rest := template[i:]; {
		case strings.HasPrefix(rest, "$'") && !quoted():
			// A template that writes $'...' runs under a shell that has it, where a backslash keeps the quote after it from ending it.
			push(frameAnsi)
			return 2
		case strings.HasPrefix(rest, "$(("):
			push(frameArith)
			return 3
		case strings.HasPrefix(rest, "$("):
			push(frameCommand)
			return 2
		case strings.HasPrefix(rest, "${"):
			push(frameBrace)
			return 2
		}
		return 1
	}
	for i := 0; i < position && i < len(template); {
		c := template[i]
		switch top() {
		case frameSingle:
			if c == '\'' {
				pop()
			}
			i++
		case frameAnsi:
			switch c {
			case '\\':
				i += 2
				continue
			case '\'':
				pop()
			}
			i++
		case frameDouble:
			switch c {
			case '\\':
				i += 2
				continue
			case '"':
				pop()
			case '`':
				push(frameTick)
			case '$':
				i += dollar(i)
				continue
			}
			i++
		case frameDoc, frameDocRaw:
			// A line matching only the delimiter ends the body and starts the next queued here-document.
			if i == 0 || template[i-1] == '\n' {
				line, next := template[i:], len(template)
				if end := strings.IndexByte(line, '\n'); end >= 0 {
					line, next = line[:end], i+end+1
				}
				if reading[0].tabs {
					line = strings.TrimLeft(line, "\t")
				}
				if strings.TrimRight(line, "\r") == reading[0].word {
					pop()
					if reading = reading[1:]; len(reading) > 0 {
						push(body(reading[0]))
					}
					i = next
					continue
				}
			}
			if top() == frameDoc {
				switch c {
				case '\\':
					i += 2
					continue
				case '`':
					push(frameTick)
				case '$':
					i += dollar(i)
					continue
				}
			}
			i++
		case frameBrace:
			switch c {
			case '\\':
				i += 2
				continue
			case '}':
				pop()
			case '"':
				push(frameDouble)
			case '\'':
				if !quoted() {
					push(frameSingle)
				}
			case '`':
				push(frameTick)
			case '$':
				i += dollar(i)
				continue
			}
			i++
		case frameArith:
			switch {
			case strings.HasPrefix(template[i:], "))"):
				pop()
				i += 2
				continue
			case c == ')':
				// One closing parenthesis: this was $( (...) ... ), a command substitution starting with a subshell.
				stack[len(stack)-1] = frameCommand
			case c == '(':
				push(frameParen)
			case c == '`':
				push(frameTick)
			case c == '$':
				i += dollar(i)
				continue
			}
			i++
		default:
			// Command words: top-level command line, command substitution, or subshell.
			rest := template[i:]
			switch {
			case c == '\\':
				i += 2
				continue
			case c == '\'':
				push(frameSingle)
			case c == '"':
				push(frameDouble)
			case c == '`':
				if top() == frameTick {
					pop()
				} else {
					push(frameTick)
				}
			case c == '$':
				i += dollar(i)
				continue
			case c == '(':
				push(frameParen)
			case c == ')':
				if f := top(); f == frameParen || f == frameCommand {
					pop()
				}
			case c == '#' && (i == 0 || strings.IndexByte(" \t\n;&|()", template[i-1]) >= 0):
				// A comment runs to the end of its line, quotes and all.
				end := strings.IndexByte(rest, '\n')
				if end < 0 {
					return placeBare
				}
				i += end
				continue
			case strings.HasPrefix(rest, "<<<"):
				i += 3
				continue
			case strings.HasPrefix(rest, "<<"):
				doc, took := readHereDoc(rest[2:])
				if doc.word != "" {
					pending = append(pending, doc)
				}
				i += 2 + took
				continue
			case c == '\n' && len(pending) > 0 && top() != frameTick:
				reading, pending = pending, nil
				push(body(reading[0]))
			}
			i++
		}
	}
	for n := len(stack) - 1; n >= 0; n-- {
		switch stack[n] {
		case frameBrace:
			continue
		case frameSingle:
			return placeSingle
		case frameAnsi:
			return placeAnsi
		case frameDouble, frameDoc, frameArith:
			return placeDouble
		case frameDocRaw:
			return placeLiteral
		}
		return placeBare
	}
	return placeBare
}

// cmdQuoted reports whether byte offset position of a cmd.exe command line is inside double quotes. Outside quotes a caret makes the
// next character plain, a quote included.
func cmdQuoted(template string, position int) bool {
	quoted := false
	for i := 0; i < position && i < len(template); i++ {
		switch {
		case template[i] == '^' && !quoted:
			i++
		case template[i] == '"':
			quoted = !quoted
		}
	}
	return quoted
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

// ValueError reports that a placeholder or its value cannot be rendered safely into a command template.
type ValueError struct {
	// Name is the placeholder name without braces.
	Name string
	// Why explains why the placeholder or value was rejected, continuing a sentence starting with "{Name} ".
	Why string
}

func (e *ValueError) Error() string { return "{" + e.Name + "} " + e.Why }

// StableName returns the ICEBATH_<NAME> environment variable exported for placeholder name.
func StableName(name string) string {
	return "ICEBATH_" + strings.ToUpper(name)
}

// unknownPlaceholder matches unescaped {name} or {{name}} tokens not preceded by $.
var unknownPlaceholder = pattern(`(?<!\$)(?:\{\{(?<double>[a-z_]+)\}\}|\{(?<single>[a-z_]+)\})`)

// renderShellForOS renders template for goos and returns the shell command line and bound environment variables.
// Known placeholders bind to per-occurrence __ICEBATH_ARG_N variables formatted for the enclosing quoting context
// (posixPlace or cmdQuoted), and every value is also exported under StableName. Unknown placeholders, NUL bytes,
// Windows values with double quotes or line breaks, and POSIX placeholders inside quoted here-documents return *ValueError.
func renderShellForOS(template string, values map[string]string, goos string) (string, map[string]string, error) {
	if len(values) == 0 {
		return strings.ReplaceAll(strings.ReplaceAll(template, "{{", "{"), "}}", "}"), nil, nil
	}
	windows := goos == "windows"
	names := make([]string, 0, len(values))
	env := map[string]string{}
	for name, value := range values {
		if strings.ContainsRune(value, 0) {
			return "", nil, &ValueError{Name: name, Why: "contains a NUL byte, which cannot be passed to a command."}
		}
		names = append(names, regexp2.Escape(name))
		env[StableName(name)] = value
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
		idx := len(tokens)
		envName := fmt.Sprintf("__ICEBATH_ARG_%d", idx)
		endRune := m.RuneIndex + m.RuneLength
		at := len(string(runes[:m.RuneIndex]))
		var ref string
		if windows {
			value := values[name]
			if strings.ContainsAny(value, "\"\r\n") {
				return "", nil, &ValueError{Name: name, Why: "contains a double quote or line break, which a Windows command line cannot " +
					"carry safely. Read %" + StableName(name) + "% in the command instead, or pass a value without them."}
			}
			quoted := cmdQuoted(template, at)
			if value == "" {
				// In cmd.exe command-line mode, an empty variable leaves %VAR% unexpanded as literal text.
				// Emit empty quotes when unquoted and nothing when inside double quotes, without binding envName.
				if quoted {
					ref = ""
				} else {
					ref = `""`
				}
			} else {
				// Inside double quotes, cmd.exe treats & | < > ( ) ^ as literal text, while the target program's
				// CommandLineToArgvW treats a trailing backslash before the closing quote as an escape.
				if !quoted || endRune < len(runes) && runes[endRune] == '"' {
					value = doubleTrailingSlashes(value)
				}
				env[envName] = value
				if quoted {
					ref = "%" + envName + "%"
				} else {
					ref = `"%` + envName + `%"`
				}
			}
		} else {
			env[envName] = values[name]
			// Braces separate the variable name from any trailing identifier characters.
			switch posixPlace(template, at) {
			case placeDouble:
				ref = "${" + envName + "}"
			case placeSingle:
				ref = `'"${` + envName + `}"'`
			case placeAnsi:
				ref = `'"${` + envName + `}"$'`
			case placeLiteral:
				return "", nil, &ValueError{Name: name, Why: "appears in a quoted here-document, where the shell does not expand variables. " +
					"Remove the quotes from the delimiter, or read " + StableName(name) + " from the environment."}
			default:
				ref = `"${` + envName + `}"`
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
	if bad, _ := unknownPlaceholder().FindStringMatch(out.String()); bad != nil {
		name := bad.GroupByName("double").String()
		if name == "" {
			name = bad.GroupByName("single").String()
		}
		accepted := make([]string, 0, len(values))
		for k := range values {
			accepted = append(accepted, "{"+k+"}")
		}
		slices.Sort(accepted)
		return "", nil, &ValueError{
			Name: name,
			Why:  fmt.Sprintf("is not a recognized placeholder. Supported placeholders: %s.", strings.Join(accepted, ", ")),
		}
	}
	rendered := strings.ReplaceAll(strings.ReplaceAll(out.String(), "{{", "{"), "}}", "}")
	for _, t := range tokens {
		rendered = strings.ReplaceAll(rendered, t[0], t[1])
	}
	return rendered, env, nil
}

// shell builds an exec.Cmd that runs command through the platform shell.
func shell(command string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		cmd := exec.Command(cmp.Or(os.Getenv("COMSPEC"), "cmd.exe"))
		// /v:off disables delayed expansion regardless of registry settings so '!' stays literal.
		cmd.SysProcAttr = commandLine("/d /v:off /s /c \"" + command + "\"")
		return cmd
	}
	return exec.Command(proc.Shell(), "-c", command)
}

const (
	// commandStderrCap retains the newest 64 KiB of stderr from user commands.
	commandStderrCap = 64 << 10
	// commandTotalFactor multiplies the idle timeout to obtain the absolute deadline for a user command.
	commandTotalFactor = 10
)

// output buffers bounded command output, keeping either the first limit bytes or a trailing ring up to limit bytes,
// and signals poke whenever new bytes arrive.
type output struct {
	mu       sync.Mutex
	buf      bytes.Buffer
	ring     []byte
	head     int
	full     bool
	limit    int
	keepTail bool
	exceeded bool
	poke     chan struct{}
	overflow chan struct{}
}

func (o *output) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	var tripped bool
	o.mu.Lock()
	switch {
	case o.keepTail && o.limit > 0:
		o.writeRing(p)
	case o.limit > 0:
		if !o.exceeded {
			rem := o.limit - o.buf.Len()
			if len(p) > rem {
				if rem > 0 {
					o.buf.Write(p[:rem])
				}
				o.exceeded = true
				tripped = true
			} else {
				o.buf.Write(p)
			}
		}
	default:
		o.buf.Write(p)
	}
	o.mu.Unlock()
	if tripped && o.overflow != nil {
		select {
		case o.overflow <- struct{}{}:
		default:
		}
	}
	select {
	case o.poke <- struct{}{}:
	default:
	}
	return len(p), nil
}

// writeRing appends p into the fixed-size circular buffer, keeping only the newest o.limit bytes. Caller holds o.mu.
func (o *output) writeRing(p []byte) {
	if len(p) >= o.limit {
		o.ring = append(o.ring[:0], p[len(p)-o.limit:]...)
		o.head = 0
		o.full = true
		return
	}
	if !o.full {
		if len(o.ring)+len(p) <= o.limit {
			o.ring = append(o.ring, p...)
			if len(o.ring) == o.limit {
				o.full = true
				o.head = 0
			}
			return
		}
		first := o.limit - len(o.ring)
		o.ring = append(o.ring, p[:first]...)
		rest := p[first:]
		copy(o.ring, rest)
		o.head = len(rest)
		o.full = true
		return
	}
	first := min(len(p), o.limit-o.head)
	copy(o.ring[o.head:], p[:first])
	if first < len(p) {
		copy(o.ring, p[first:])
	}
	o.head = (o.head + len(p)) % o.limit
}

func (o *output) overflowed() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.exceeded
}

func (o *output) text() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.keepTail {
		if !o.full || o.head == 0 {
			return Readable(string(o.ring))
		}
		ordered := make([]byte, len(o.ring))
		n := copy(ordered, o.ring[o.head:])
		copy(ordered[n:], o.ring[:o.head])
		return Readable(string(ordered))
	}
	return Readable(o.buf.String())
}

// ShellTemplate renders template for the platform shell with placeholders bound to environment variables,
// then runs it in a tracked process group with filtered credentials and passthrough env vars.
// It returns a *ValueError without starting a process if any placeholder or value is invalid.
func (j *Job) ShellTemplate(ctx context.Context, template string, values map[string]string, timeout time.Duration, passthrough []string, purpose string) (string, string, error) {
	command, argEnv, err := renderShellForOS(template, values, runtime.GOOS)
	if err != nil {
		return "", "", err
	}
	return j.runShell(ctx, command, argEnv, timeout, passthrough, purpose, BodyCap)
}

// runShell executes a rendered shell command with idle and total deadlines and bounded stdout and stderr capture.
func (j *Job) runShell(ctx context.Context, command string, argEnv map[string]string, timeout time.Duration, passthrough []string, purpose string, stdoutCap int) (string, string, error) {
	// Do not run local profile commands on this host when the profile is hosted remotely.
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
	overflow := make(chan struct{}, 1)
	stdout := &output{limit: stdoutCap, poke: poke, overflow: overflow}
	stderr := &output{limit: commandStderrCap, keepTail: true, poke: poke}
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
	total := timeout * commandTotalFactor
	idle := time.NewTimer(timeout)
	defer idle.Stop()
	deadline := time.NewTimer(total)
	defer deadline.Stop()
	limitReason := fmt.Sprintf("command output exceeded the %d-byte limit", stdoutCap)
	for {
		select {
		case <-done:
			code, _ := p.Poll()
			out, errOut := stdout.text(), stderr.text()
			if stdout.overflowed() {
				return out, errOut, &ExitError{Command: command, Code: code, Stdout: out, Stderr: errOut, Reason: limitReason}
			}
			if code != 0 {
				return out, errOut, &ExitError{Command: command, Code: code, Stdout: out, Stderr: errOut}
			}
			return out, errOut, nil
		case <-overflow:
			p.KillTree()
			<-done
			code, _ := p.Poll()
			out, errOut := stdout.text(), stderr.text()
			return out, errOut, &ExitError{Command: command, Code: code, Stdout: out, Stderr: errOut, Reason: limitReason}
		case <-poke:
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(timeout)
		case <-idle.C:
			p.KillTree()
			<-done
			return stdout.text(), stderr.text(), &TimeoutError{Command: command, Timeout: timeout}
		case <-deadline.C:
			p.KillTree()
			<-done
			return stdout.text(), stderr.text(), &TimeoutError{Command: command, Timeout: total, Total: true}
		case <-ctx.Done():
			p.KillTree()
			<-done
			return stdout.text(), stderr.text(), ctx.Err()
		}
	}
}
