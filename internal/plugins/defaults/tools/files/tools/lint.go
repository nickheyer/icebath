package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
	"go.yaml.in/yaml/v3"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
	"github.com/lotekrelay/icebath/v2/internal/tools/diff"
	lockfence "github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/jsonx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/safetext"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// shellLinter returns the shell linter command for a file extension. It reports false when no shell linter checks the extension, and
// a .tsx file is left to language servers.
func shellLinter(extension string) (string, bool) {
	switch extension {
	case ".js":
		return "node --check {file} 2>&1", true
	case ".ts":
		return "npx tsc --noEmit {file} 2>&1", true
	case ".go":
		return "go vet {file} 2>&1", true
	case ".rs":
		return "rustfmt --check {file} 2>&1", true
	}
	return "", false
}

// managedLinter returns the host linter run through managed Node.js instead of a shell command for a file extension. It reports false
// when the extension is not JavaScript or TypeScript.
func managedLinter(extension string) ([]string, bool) {
	switch extension {
	case ".js":
		return []string{"node", "--check"}, true
	case ".ts":
		return []string{"npx", "tsc", "--noEmit"}, true
	}
	return nil, false
}

// Extensions skipped when an active language server already checks the file.
var serverChecked = []string{".ts", ".go", ".rs"}

// Extensions that invoke workspace-local toolchains.
var projectToolchain = []string{".ts", ".rs"}

// unusable returns the lowercase output substrings indicating that the linter binary program is present but unusable.
func unusable(program string) []string {
	switch program {
	case "npx":
		return []string{"this is not the tsc command", "could not determine executable to run", "not found in npm registry"}
	case "rustfmt":
		return []string{"no input filename given", "error: not a workspace"}
	case "go":
		return []string{"cannot find package", "go: cannot find main module"}
	}
	return nil
}

// lintSkip is an in-process check's result when its required program is missing.
const lintSkip = "__SKIP__"

// parser returns the in-process syntax validator for a structured file format by extension, or nil when no validator checks the format.
func parser(extension string) func(content string) (bool, string) {
	switch extension {
	case ".json":
		return lintJSON
	case ".yaml", ".yml":
		return lintYAML
	case ".toml":
		return lintTOML
	}
	return nil
}

// contentChecked reports whether the linter for extension operates on in-memory content.
func contentChecked(extension string) bool { return parser(extension) != nil || extension == ".py" }

// position returns the 1-based line and column for a byte offset in text.
func position(text string, offset int) (int, int) {
	offset = min(max(offset, 0), len(text))
	line := strings.Count(text[:offset], "\n") + 1
	start := strings.LastIndexByte(text[:offset], '\n') + 1
	return line, utf8.RuneCountInString(text[start:offset]) + 1
}

// plainConstants replaces NaN, Infinity and -Infinity outside strings with same-length numbers, matching a permissive JSON reader.
func plainConstants(text string) string {
	out := []byte(text)
	for i := 0; i < len(out); i++ {
		switch {
		case out[i] == '"':
			for i++; i < len(out) && out[i] != '"'; i++ {
				if out[i] == '\\' {
					i++
				}
			}
		case strings.HasPrefix(text[i:], "NaN"):
			copy(out[i:], "0  ")
			i += 2
		case strings.HasPrefix(text[i:], "Infinity"):
			copy(out[i:], "0       ")
			i += 7
		case strings.HasPrefix(text[i:], "-Infinity"):
			copy(out[i:], "-0       ")
			i += 8
		}
	}
	return string(out)
}

// lintJSON validates JSON syntax (allowing NaN and Infinity) and reports the line and column of any syntax error.
func lintJSON(content string) (bool, string) {
	if strings.HasPrefix(content, utf8BOM) {
		return false, "invalid JSON: unexpected byte order mark (U+FEFF) at the start of the text (line 1, column 1)"
	}
	text := plainConstants(content)
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var value any
	err := decoder.Decode(&value)
	if err == nil {
		if _, more := decoder.Token(); more != io.EOF {
			line, column := position(text, int(decoder.InputOffset()))
			return false, "invalid JSON: extra data after the document (line " + strconv.Itoa(line) + ", column " + strconv.Itoa(column) + ")"
		}
		return true, ""
	}
	offset := len(text)
	var syntax *json.SyntaxError
	message := err.Error()
	switch {
	case errors.As(err, &syntax):
		offset = int(syntax.Offset)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		message = "unexpected end of the document"
	}
	line, column := position(text, offset)
	return false, "invalid JSON: " + message + " (line " + strconv.Itoa(line) + ", column " + strconv.Itoa(column) + ")"
}

// lintYAML checks every document in the YAML stream.
func lintYAML(content string) (bool, string) {
	decoder := yaml.NewDecoder(strings.NewReader(content))
	for {
		var node yaml.Node
		err := decoder.Decode(&node)
		if errors.Is(err, io.EOF) {
			return true, ""
		}
		if err != nil {
			return false, err.Error()
		}
	}
}

// lintTOML validates TOML syntax and reports the line and column of the first decode error.
func lintTOML(content string) (bool, string) {
	var document map[string]any
	err := toml.Unmarshal([]byte(content), &document)
	if err == nil {
		return true, ""
	}
	var decoding *toml.DecodeError
	if errors.As(err, &decoding) {
		line, column := decoding.Position()
		return false, strings.TrimPrefix(decoding.Error(), "toml: ") + " (at line " + strconv.Itoa(line) + ", column " + strconv.Itoa(column) + ")"
	}
	return false, err.Error()
}

// lintPython parses Python source in the command environment (falling back to host Python) and reports syntax errors.
func (o *ops) lintPython(content string) (bool, string) {
	code := "import sys, ast\n" +
		"src = sys.stdin.buffer.read()\n" +
		"try:\n" +
		"    compile(src, '<file>', 'exec', flags=ast.PyCF_ONLY_AST, dont_inherit=True)\n" +
		"except SyntaxError as e:\n" +
		"    kind = {'IndentationError': 'indentation error', 'TabError': 'tab error'}.get(type(e).__name__, 'syntax error')\n" +
		"    loc = ' (line %d, column %d)' % (e.lineno, e.offset or 0) if e.lineno else ''\n" +
		"    print('ICEBATH_LINT:' + kind + ': ' + str(e.msg) + loc)\n" +
		"except (ValueError, MemoryError, RecursionError) as e:\n" +
		"    print('ICEBATH_LINT:syntax error: ' + str(e))\n" +
		"else:\n" +
		"    print('ICEBATH_LINT:OK')\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(code))
	command := func(py string) string {
		return py + ` -c "import base64; exec(base64.b64decode('` + encoded + `').decode())"`
	}
	result := o.execStdin(command(o.python()), "", 0, &content)
	if result.code != 0 && strings.Contains(result.output, "python3") {
		result = o.execStdin(command("python"), "", 0, &content)
	}
	out := clean(result.output)
	at := strings.LastIndex(out, "ICEBATH_LINT:")
	if at < 0 {
		// Fall back to host Python when the command environment does not have Python.
		out = o.lintHere(code, content)
		if at = strings.LastIndex(out, "ICEBATH_LINT:"); at < 0 {
			return true, lintSkip
		}
	}
	verdict, _, _ := strings.Cut(out[at+len("ICEBATH_LINT:"):], "\n")
	if verdict = strings.TrimSpace(verdict); verdict == "OK" {
		return true, ""
	}
	return false, verdict
}

// lintHere runs the Python AST check using host or managed Python, returning "" if neither is available.
func (o *ops) lintHere(code, content string) string {
	env := o.r.terminal.ChildEnv(o.cfg, nil)
	python, err := o.r.packages.Python(o.ctx, o.cfg, env, "Checking Python syntax")
	if err != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(o.ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, python, "-c", code)
	cmd.Stdin = strings.NewReader(content)
	cmd.Env = proc.Environ(env)
	proc.HideWindow(cmd)
	output, _ := lockfence.CombinedOutput(cmd)
	return strings.ToValidUTF8(string(output), "�")
}

// jsonConstant returns the first non-standard JSON constant (NaN, Infinity, -Infinity) outside strings, or "" if absent.
func jsonConstant(text string) string {
	if !strings.Contains(text, "NaN") && !strings.Contains(text, "Infinity") {
		return ""
	}
	body := strings.TrimPrefix(text, utf8BOM)
	if ok, _ := lintJSON(body); !ok {
		return ""
	}
	for i := 0; i < len(body); i++ {
		switch body[i] {
		case '"':
			for i++; i < len(body) && body[i] != '"'; i++ {
				if body[i] == '\\' {
					i++
				}
			}
		case 'N':
			return "NaN"
		case 'I':
			return "Infinity"
		case '-':
			if strings.HasPrefix(body[i+1:], "Infinity") {
				return "-Infinity"
			}
		}
	}
	return ""
}

// refuseConstant rejects a JSON write if it introduces NaN, Infinity, or -Infinity where none existed before.
func refuseConstant(path, content string, before *string) string {
	constant := jsonConstant(content)
	if constant == "" || before != nil && jsonConstant(*before) != "" {
		return ""
	}
	return "Refusing to write '" + path + "': candidate content uses " + constant + ", which is not valid JSON. The file was NOT created or " +
		"modified. Use null or a string instead and retry."
}

// refuseUnparsed rejects invalid JSON, YAML, or TOML content before writing to disk.
func refuseUnparsed(path, content string) string {
	extension := ext(path)
	parse := parser(extension)
	if parse == nil {
		return ""
	}
	ok, message := parse(content)
	if ok || message == lintSkip {
		return ""
	}
	return "Refusing to write '" + path + "': candidate content fails " + extension + " syntax validation (" + message + "). The file was NOT " +
		"created or modified. Fix the content and retry."
}

// lint runs either an in-process syntax check or a shell/managed linter for path.
func (o *ops) lint(path string, content *string) *lintResult {
	extension := ext(path)
	check := parser(extension)
	if extension == ".py" {
		check = o.lintPython
	}
	if check != nil {
		if content == nil {
			read := o.exec("cat "+o.path(path)+" 2>/dev/null", "", 0)
			if read.code != 0 {
				return &lintResult{ok: true, skipped: true, message: "Failed to read " + path + " for lint"}
			}
			content = &read.output
		}
		ok, message := check(*content)
		if message == lintSkip {
			return &lintResult{ok: true, skipped: true, message: "No linter available for " + extension + " (missing dependency)"}
		}
		if ok {
			return &lintResult{ok: true}
		}
		return &lintResult{output: message}
	}
	command, ok := shellLinter(extension)
	if !ok {
		return &lintResult{ok: true, skipped: true, message: "No linter for " + extension + " files"}
	}
	program := fields(command)[0]
	switch {
	case extension == ".ts" && o.tsconfig(path):
		return &lintResult{ok: true, skipped: true, message: "Project tsconfig.json found, so per-file tsc is skipped (single-file tsc can't resolve " +
			"project aliases/globals, so use the LSP tier or `tsc -p tsconfig.json` for real diagnostics)."}
	case slices.Contains(serverChecked, extension) && o.serverChecks(path):
		return &lintResult{ok: true, skipped: true, message: "LSP server handles " + extension + ", so the shell linter is skipped"}
	case slices.Contains(projectToolchain, extension) && o.host && !tools.Trusted(o.cfg, o.base, o.working()...):
		return &lintResult{ok: true, skipped: true, message: program + " skipped: untrusted workspace (add it to " + toolsconfig.TrustedWorkspaces +
			" to lint " + extension + " here)"}
	}
	var result run
	if spec, managed := managedLinter(extension); managed && o.host {
		program = spec[0]
		checked, found := o.managedLint(spec, path)
		if !found {
			return &lintResult{ok: true, skipped: true, message: program + " not available (Icebath-managed Node not installed)"}
		}
		result = checked
	} else if !o.has(program) {
		return &lintResult{ok: true, skipped: true, message: program + " not available"}
	} else {
		result = o.exec(strings.ReplaceAll(command, "{file}", o.nativeArg(path)), "", 30*time.Second)
	}
	if result.code != 0 && unusableLinter(program, result.output) {
		return &lintResult{ok: true, skipped: true, message: notUsable(program, result.output)}
	}
	return &lintResult{ok: result.code == 0, output: jsonx.PyStrip(result.output)}
}

// notUsable formats an unusable-linter message from the first non-blank stripped line (up to 200 chars).
func notUsable(program, output string) string {
	cleaned := jsonx.PyStrip(safetext.StripANSI(output))
	line := cleaned
	for _, l := range diff.Split(cleaned) {
		if t := jsonx.PyStrip(l); t != "" {
			line = t
			break
		}
	}
	return program + " not usable: " + strs.Head(line, 200)
}

// managedLintLimit caps captured managed linter output bytes before draining the rest.
const managedLintLimit = 1 << 20

// managedLint runs a Node-based linter on the host using an already-installed managed Node binary.
func (o *ops) managedLint(spec []string, path string) (run, bool) {
	executable := packages.Which(spec[0], o.r.packages.EnvFor([]string{packages.NPM}, map[string]string{"PATH": ""})["PATH"])
	if executable == "" {
		return run{}, false
	}
	file, dir := o.full(path), o.base
	if windows {
		file, dir = msysToWindows(file), msysToWindows(dir)
	}
	env := proc.Environ(o.r.packages.EnvFor([]string{packages.NPM}, o.r.terminal.ChildEnv(o.cfg, nil)))
	return runManagedLint(o.ctx, executable, append(slices.Clone(spec[1:]), file), dir, env, spec[0], 30*time.Second), true
}

// runManagedLint executes a managed linter command under timeout, draining output past managedLintLimit and killing surviving descendants on timeout.
func runManagedLint(parent context.Context, executable string, args []string, dir string, env []string, program string, timeout time.Duration) run {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	cmd := exec.Command(executable, args...)
	cmd.Dir = dir
	cmd.Env = env
	terminal.NewSession(cmd)
	watched, err := terminal.Start(cmd, nil)
	if err != nil {
		return run{output: err.Error(), code: 1}
	}
	defer watched.Output().Close()
	stopWatch := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		select {
		case <-ctx.Done():
			watched.KillTree()
			// Closing the read end unblocks io.ReadAll if an escaped descendant keeps the pipe open.
			watched.Output().Close()
		case <-stopWatch:
		}
	}()
	output, _ := io.ReadAll(io.LimitReader(watched.Output(), managedLintLimit+1))
	overflow := len(output) > managedLintLimit
	if overflow {
		output = output[:managedLintLimit]
		_, _ = io.Copy(io.Discard, watched.Output())
	}
	code, _ := watched.Wait(0)
	close(stopWatch)
	<-watchDone
	if ctx.Err() == context.DeadlineExceeded {
		return run{output: program + " timed out after " + timeout.String(), code: 124}
	}
	if overflow {
		return run{output: program + " output exceeded 1 MiB", code: 1}
	}
	return run{output: strings.ToValidUTF8(string(output), "\uFFFD"), code: code}
}

func unusableLinter(program, output string) bool {
	lower := strings.ToLower(output)
	for _, fragment := range unusable(program) {
		if strings.Contains(lower, fragment) {
			return true
		}
	}
	return false
}

// tsconfig reports whether a tsconfig.json exists in path's directory or any ancestor directory on the host.
func (o *ops) tsconfig(path string) bool {
	if !o.host {
		return false
	}
	dir := filepath.Dir(o.full(path))
	for {
		if fsx.IsFile(filepath.Join(dir, "tsconfig.json")) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// lintDelta runs post-write linting and filters out pre-existing errors when the previous content is known.
func (o *ops) lintDelta(path string, before, after *string) *lintResult {
	post := o.lint(path, after)
	if post.ok || post.skipped || before == nil {
		return post
	}
	pre := o.lint(path, before)
	if pre.ok || pre.skipped || pre.output == "" {
		return post
	}
	added := introduced(pre.output, post.output)
	if len(added) == 0 {
		return &lintResult{output: post.output, message: "Pre-existing lint errors: this edit didn't introduce new ones, but the file is still broken."}
	}
	return &lintResult{output: "New lint errors introduced by this edit (pre-existing errors filtered out):\n" + strings.Join(added, "\n")}
}

// introduced returns new non-blank lint lines in after that were absent from before (comparing trimmed lines).
func introduced(before, after string) []string {
	old := map[string]bool{}
	for _, line := range diff.Split(before) {
		if t := jsonx.PyStrip(line); t != "" {
			old[t] = true
		}
	}
	var added []string
	for _, line := range diff.Split(after) {
		if t := jsonx.PyStrip(line); t != "" && !old[t] {
			added = append(added, line)
		}
	}
	return added
}

// working returns the session working directory if the platform vouches for workspace trust.
func (o *ops) working() []string {
	if !tools.Vouches(o.call.Env.Platform) {
		return nil
	}
	return []string{o.call.Env.Cwd}
}
