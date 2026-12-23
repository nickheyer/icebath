package tools

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	filesconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/config"
	filespackages "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/files/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

var errNotRegular = errors.New("not a regular file")

// run is one command's outcome in a file operation.
type run struct {
	output string
	code   int
	// Working directory missing on the target terminal backend.
	cwdError string
}

// commands caches per-environment tool availability and paths across calls.
type commands struct {
	mu    sync.Mutex
	env   terminal.Environment
	found map[string]bool
	rg    string
	// ordered caches whether each rg binary supports --sortr=modified (nil if supported, error string otherwise).
	ordered map[string]*string
	// homeDir caches the resolved sandbox user home directory.
	homeDir string
}

func (c *commands) home(ask func() string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.homeDir == "" {
		c.homeDir = ask()
	}
	return c.homeDir
}

// ops executes file operations for a single tool call, using direct host I/O when enabled or terminal commands otherwise.
type ops struct {
	r     *registrant
	ctx   context.Context
	call  *tools.Call
	cfg   *config.Config
	lease *terminal.Lease
	env   terminal.Environment
	// host indicates whether the backend operates on local host files.
	host bool
	// native enables direct host file I/O.
	native bool
	// Base working directory for relative paths and commands.
	base  string
	cache *commands
	track *track
	// err stores the first terminal environment error and aborts subsequent commands.
	err error
	// trial collects dry-run edits without writing to disk (nil during real execution).
	trial *trial
}

// exec runs command in cwd (defaulting to o.base), returning early if o.err is already set.
func (o *ops) exec(command, cwd string, timeout time.Duration) run {
	return o.execStdin(command, cwd, timeout, nil)
}

func (o *ops) execStdin(command, cwd string, timeout time.Duration, stdin *string) run {
	if o.err != nil {
		return run{output: o.err.Error(), code: -1}
	}
	if cwd == "" {
		cwd = o.base
	}
	result, err := o.env.Execute(o.ctx, command, terminal.Exec{Cwd: cwd, Timeout: timeout, Stdin: stdin, Raw: true})
	if err != nil {
		o.err = err
		return run{output: err.Error(), code: -1}
	}
	out := run{output: result.Output, code: result.Code}
	if out.code == 126 && strings.Contains(out.output, "cd: ") {
		hint := ""
		if o.lease.Backend.Container {
			hint = ". A container backend takes a path inside the container, such as /workspace"
		}
		out.output = fmt.Sprintf("working directory %q does not exist on the active terminal backend (check terminal.cwd or the session cwd%s). %s",
			cwd, hint, strings.TrimSpace(out.output))
		out.cwdError = out.output
	}
	if result.StdinError != "" && out.code == 0 {
		out.code = 1
	}
	return out
}

// path quotes a path for shell execution, converting Windows paths to Git Bash format when targeting Windows.
func (o *ops) path(p string) string { return quote(bashPathFor(p, o.windowsTarget())) }

// quote single-quotes a string for a POSIX shell.
func quote(word string) string { return "'" + strings.ReplaceAll(word, "'", `'"'"'`) + "'" }

// nativeArg quotes a path for native Windows tools using forward-slash drive paths.
func (o *ops) nativeArg(p string) string {
	if o.windowsTarget() && p != "" {
		p = strings.ReplaceAll(msysToWindowsFor(p, true), `\`, "/")
	}
	return quote(p)
}

// lockKey scopes an in-process path mutex to the remote lease when not operating on local host files.
func (o *ops) lockKey(p string) string {
	if o.host || o.lease == nil || o.lease.Key == "" || p == "" {
		return p
	}
	return o.lease.Key + "\x00" + p
}

// has reports whether cmd is available in the environment, caching results except for rg.
func (o *ops) has(cmd string) bool {
	if cmd == "rg" {
		return o.rg() != ""
	}
	o.cache.mu.Lock()
	found, ok := o.cache.found[cmd]
	o.cache.mu.Unlock()
	if ok {
		return found
	}
	result := o.exec("command -v "+cmd+" >/dev/null 2>&1 && echo 'yes'", "", 0)
	if result.cwdError != "" || result.code == -1 {
		return false
	}
	found = strings.TrimSpace(result.output) == "yes"
	o.cache.mu.Lock()
	o.cache.found[cmd] = found
	o.cache.mu.Unlock()
	return found
}

// rg locates ripgrep in the environment (including managed installs and common Windows locations), or returns "".
func (o *ops) rg() string {
	o.cache.mu.Lock()
	cached := o.cache.rg
	o.cache.mu.Unlock()
	if cached != "" {
		return cached
	}
	keep := func(found string) string {
		o.cache.mu.Lock()
		o.cache.rg = found
		o.cache.mu.Unlock()
		return found
	}
	if o.host {
		if found := o.r.managedRg(); found != "" {
			return keep(found)
		}
	}
	if result := o.exec("command -v rg 2>/dev/null", "", 0); result.code == 0 && strings.TrimSpace(result.output) != "" {
		found := strings.Split(strings.TrimSpace(result.output), "\n")[0]
		if found == "yes" {
			found = "rg"
		}
		return keep(found)
	}
	if windows && o.host {
		// Check standard Windows install locations for Cargo, Scoop, and WinGet.
		profile := o.cfg.Getenv("USERPROFILE")
		if profile == "" {
			profile, _ = os.UserHomeDir()
		}
		scoop := o.cfg.Getenv("SCOOP")
		if scoop == "" {
			scoop = filepath.Join(profile, "scoop")
		}
		candidates := []string{filepath.Join(profile, ".cargo", "bin", "rg.exe"), filepath.Join(scoop, "shims", "rg.exe")}
		if local := o.cfg.Getenv("LOCALAPPDATA"); local != "" {
			candidates = append(candidates, filepath.Join(local, "Microsoft", "WinGet", "Links", "rg.exe"))
		}
		for _, candidate := range candidates {
			if fsx.IsFile(candidate) {
				return keep(strings.ReplaceAll(candidate, `\`, "/"))
			}
		}
	}
	return ""
}

// managedRg returns the managed ripgrep binary path with forward slashes, or "" if not installed.
func (r *registrant) managedRg() string {
	installed, err := r.packages.Installed(filespackages.Ripgrep, false)
	if err != nil || installed == nil || installed.Binary == "" {
		return ""
	}
	if !fsx.IsFile(installed.Binary) {
		return ""
	}
	return strings.ReplaceAll(installed.Binary, `\`, "/")
}

// bareExecutable matches an executable name that a shell command can hold without quotes, compiled on first use.
var bareExecutable = lazyRegexp(`^[A-Za-z0-9_.-]+$`)

// executable quotes an executable path for shell invocation without applying host-only Windows conversions on remotes.
func (o *ops) executable(p string) string {
	if bareExecutable().MatchString(p) {
		return p
	}
	if o.host {
		return o.nativeArg(p)
	}
	return quote(p)
}

// full resolves a relative path against o.base for host filesystem access.
func (o *ops) full(p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(o.base, p)
}

// sentinel returns a random separator line for splitting a command's output, so file content can't forge it.
func sentinel(prefix string) string {
	return prefix + strs.Random(16) + "__"
}

// Probe markers printed for non-regular files and missing paths.
const (
	notRegularMark = "__icebath_not_regular__"
	missingMark    = "__icebath_missing__"
)

// Terminal OSC sequences and shell fence markers that clean strips, each compiled on first use.
var (
	osc   = lazyRegexp("\x1b\\][^\x07\x1b]*(?:\x07|\x1b\\\\)")
	fence = lazyRegexp("'?\x07?__ICEBATH_FENCE_[A-Za-z0-9]+__\x07?'?")
)

// clean strips terminal OSC title sequences and shell fence markers from command output.
func clean(text string) string {
	if text == "" {
		return text
	}
	var b strings.Builder
	sequence, marker := osc(), fence()
	for _, line := range strings.SplitAfter(text, "\n") {
		wrapped := strings.Contains(line, "__ICEBATH_FENCE_") || strings.Contains(line, "\x1b]")
		cleaned := strings.ReplaceAll(marker.ReplaceAllString(sequence.ReplaceAllString(line, ""), ""), "\x07", "")
		if wrapped && strings.Trim(cleaned, "'\r\n\t ") == "" {
			continue
		}
		b.WriteString(cleaned)
	}
	return b.String()
}

func fields(s string) []string { return strings.FieldsFunc(s, unicode.IsSpace) }

// integer parses a trimmed base-10 integer.
func integer(s string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	return n, err == nil
}

// base64Text matches standard base64 text with its padding, compiled on first use.
var base64Text = lazyRegexp(`^[A-Za-z0-9+/]+={0,2}$`)

// unbase64 strips whitespace and decodes base64 output, returning false on invalid input.
func unbase64(text string) ([]byte, bool) {
	encoded := strings.Join(fields(clean(text)), "")
	if encoded == "" {
		return []byte{}, true
	}
	if !base64Text().MatchString(encoded) {
		return nil, false
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	return data, err == nil
}

// fenced runs body and extra commands delimited by sentinel lines, returning the segments, exit status, raw reply, and validity.
func (o *ops) fenced(body string, more ...string) (segments []string, status int, statusOK bool, reply run, fenced bool) {
	mark := sentinel("__ICEBATH_RB_")
	echo := "echo " + mark
	var rest strings.Builder
	for _, cmd := range more {
		rest.WriteString(echo + "; " + cmd + "; ")
	}
	reply = o.exec("{ set +x; } 2>/dev/null; "+echo+"; "+body+"; __hb=$?; "+rest.String()+echo+"; echo $__hb", "", 0)
	parts := strings.Split(reply.output, mark+"\n")
	if len(parts) != len(more)+3 {
		return nil, 0, false, reply, false
	}
	tail := fields(clean(parts[len(parts)-1]))
	if len(tail) == 0 {
		return parts[1 : len(parts)-1], 0, false, reply, true
	}
	status, statusOK = integer(tail[0])
	return parts[1 : len(parts)-1], status, statusOK, reply, true
}

// sized reports whether the data length equals the number in the segment.
func sized(data []byte, segment string) bool {
	tokens := fields(clean(segment))
	if len(tokens) != 1 {
		return false
	}
	n, err := strconv.Atoi(tokens[0])
	return err == nil && n == len(data)
}

// sample reads up to n leading bytes from path via base64.
func (o *ops) sample(path string, n int) ([]byte, bool) {
	segments, status, ok, _, fenced := o.fenced("head -c " + strconv.Itoa(n) + " " + o.path(path) + " 2>/dev/null | base64")
	if !fenced || !ok || status != 0 {
		return nil, false
	}
	return unbase64(segments[0])
}

// exactBytes reads the exact bytes of path using native I/O, base64, or od fallback, returning a run error on failure.
func (o *ops) exactBytes(path string) ([]byte, *run) {
	if o.native {
		if data, ok := nativeRead(o.full(path)); ok {
			return data, nil
		}
	}
	arg := o.path(path)
	garbled := &run{output: path + ": the backend returned a garbled byte-exact read", code: 1}
	segments, status, ok, reply, fenced := o.fenced("base64 < "+arg, "wc -c < "+arg)
	switch {
	case !fenced && reply.code != 0:
		return nil, &reply
	case !fenced || !ok:
		return nil, garbled
	case status == 127:
		return o.exactBytesOd(path)
	case status != 0:
		return nil, readFailure(path, segments[0], status)
	}
	data, decoded := unbase64(segments[0])
	if !decoded || !sized(data, segments[1]) {
		return nil, garbled
	}
	return data, nil
}

// exactBytesOd reads exact bytes using od when base64 is unavailable.
func (o *ops) exactBytesOd(path string) ([]byte, *run) {
	arg := o.path(path)
	unavailable := &run{output: path + ": this backend has neither base64 nor od, so a byte-exact read is unavailable", code: 1}
	segments, status, ok, reply, fenced := o.fenced("od -An -v -tx1 < "+arg, "wc -c < "+arg)
	switch {
	case !fenced && reply.code != 0:
		return nil, &reply
	case !fenced || !ok || status == 127:
		return nil, unavailable
	case status != 0:
		return nil, readFailure(path, segments[0], status)
	}
	data, err := hex.DecodeString(strings.Join(fields(clean(segments[0])), ""))
	if err != nil || !sized(data, segments[1]) {
		return nil, &run{output: path + ": the backend returned a garbled byte-exact read", code: 1}
	}
	return data, nil
}

// readFailure returns the environment's message for a failed read, otherwise its exit status.
func readFailure(path, payload string, status int) *run {
	message := strings.TrimSpace(clean(payload))
	if message == "" {
		message = path + ": exit " + strconv.Itoa(status)
	}
	return &run{output: message, code: status}
}

// nativeRead reads an entire regular file directly from disk, returning false otherwise.
func nativeRead(path string) ([]byte, bool) {
	f, err := openRegular(path)
	if err != nil || f == nil {
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	return data, err == nil
}

// probe returns a file's byte size and status ("ok", "missing", "not_regular", "bad_size", "env_unavailable", or cwdError).
func (o *ops) probe(path string) (int64, string) {
	if o.native {
		st, err := os.Stat(o.full(path))
		switch {
		case err == nil && st.Mode().IsRegular():
			return st.Size(), "ok"
		case err == nil:
			return 0, "not_regular"
		case os.IsNotExist(err):
			if _, lerr := os.Lstat(o.full(path)); lerr == nil {
				return 0, "not_regular"
			}
			return 0, "missing"
		}
	}
	arg := o.path(path)
	result := o.exec("if [ -f "+arg+" ];then wc -c < "+arg+" 2>/dev/null;elif [ -e "+arg+" ] || [ -L "+arg+" ];then echo "+notRegularMark+
		";else echo "+missingMark+";fi", "", 0)
	out := strings.TrimSpace(clean(result.output))
	switch {
	case out == missingMark:
		return 0, "missing"
	case out == notRegularMark:
		return 0, "not_regular"
	case result.code != 0:
		if result.cwdError != "" {
			return 0, result.cwdError
		}
		return 0, "env_unavailable"
	}
	n, ok := integer(out)
	if !ok {
		return 0, "bad_size"
	}
	return int64(n), "ok"
}

// unavailable converts a failed probe status into a readResult error.
func unavailable(path, status string) *readResult {
	if status != "env_unavailable" {
		return &readResult{Error: status}
	}
	return &readResult{Error: "Terminal environment unavailable: could not stat " + path + " (the sandbox may still be starting or was removed). Retry shortly."}
}

// notRegular returns the error for an existing path that would block a read.
func notRegular(path string) *readResult {
	return &readResult{Error: "Cannot read '" + path + "': not a regular file (directory, dangling symlink, FIFO, socket, or device). Reading it could " +
		"block indefinitely."}
}

// lineLimit returns the character limit for a line.
func (o *ops) lineLimit() int { return o.cfg.GetInt(toolsconfig.OutputMaxLineLength) }

// number formats lines with 1-based line numbers starting at start, truncating lines past the configured limit.
func (o *ops) number(content string, start int) string {
	limit := o.lineLimit()
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	var b strings.Builder
	for i, line := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strconv.Itoa(start + i))
		b.WriteByte('|')
		if utf8.RuneCountInString(line) <= limit {
			b.WriteString(line)
		} else {
			b.WriteString(strs.Head(line, limit) + "... [truncated]")
		}
	}
	return b.String()
}

// longLines reports whether any line in content exceeds the configured line length limit.
func (o *ops) longLines(content string) bool {
	limit := o.lineLimit()
	for line := range strings.SplitSeq(content, "\n") {
		if utf8.RuneCountInString(line) > limit {
			return true
		}
	}
	return false
}

// python returns the Python executable path for snippet execution.
func (o *ops) python() string {
	if o.host {
		env := o.r.terminal.ChildEnv(o.cfg, nil)
		key, _ := terminal.PathKey(env)
		if py := hostPython(o.r.packages.Path(env[key])); py != "" {
			return o.path(py)
		}
	}
	return "python3"
}

// hostPythons caches resolved Python binary paths per PATH value.
var hostPythons sync.Map

// hostPython finds python3 or python on path, ignoring Windows Store app execution aliases.
func hostPython(path string) string {
	if found, ok := hostPythons.Load(path); ok {
		return found.(string)
	}
	found := ""
	for _, name := range []string{"python3", "python"} {
		if p := packages.Which(name, path); p != "" && !(windows && strings.Contains(strings.ToLower(p), `\microsoft\windowsapps\`)) {
			found = p
			break
		}
	}
	hostPythons.Store(path, found)
	return found
}

// snippet executes a base64-encoded Python snippet, falling back from python3 to python if needed.
func (o *ops) snippet(code string) run {
	encoded := base64.StdEncoding.EncodeToString([]byte(code))
	command := func(py string) string {
		return py + ` -c "import base64; exec(base64.b64decode('` + encoded + `').decode())"`
	}
	result := o.exec(command(o.python()), "", 0)
	if result.code != 0 && strings.Contains(result.output, "python3") {
		result = o.exec(command("python"), "", 0)
	}
	return result
}

// pyString returns the text as a Python string literal, with every non-ASCII character escaped.
func pyString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r >= ' ' && r <= '~':
			b.WriteRune(r)
		case r > 0xffff:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// digest returns the lowercase hex SHA-256 hash of data.
func digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// decode converts bytes to UTF-8, replacing invalid sequences with U+FFFD.
func decode(data []byte) string {
	if utf8.Valid(data) {
		return string(data)
	}
	return strings.ToValidUTF8(string(data), "�")
}

// unguarded reports whether the stale-write guard is disabled by config or environment override.
func (o *ops) unguarded() bool {
	return !o.cfg.GetBool(filesconfig.StateGuard) || config.Yes(o.cfg.Getenv(filesconfig.NoStateGuardEnv))
}
