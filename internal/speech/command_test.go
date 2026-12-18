package speech

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestRenderShellPOSIXExecution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX /bin/sh execution test runs on Unix")
	}

	dir := t.TempDir()
	pwn := filepath.Join(dir, "pwned")
	evil := "/tmp/a'; touch " + pwn + "; '.wav"

	run := func(template string, values map[string]string) string {
		t.Helper()
		rendered, env, err := renderShellForOS(template, values, "linux")
		if err != nil {
			t.Fatalf("renderShellForOS(%q) error = %v", template, err)
		}
		cmd := exec.Command("/bin/sh", "-c", rendered)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, envSlice(env)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("sh -c %q failed: %v (output: %q)", rendered, err, out)
		}
		return string(out)
	}

	if got := run(`printf '%s\n' {x}`, map[string]string{"x": evil}); got != evil+"\n" {
		t.Fatalf("direct placeholder output = %q, want %q", got, evil+"\n")
	}
	if _, err := os.Stat(pwn); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("injection created %s", pwn)
	}

	if got := run(`sh -c 'printf "%s\n" "$ICEBATH_X"'`, map[string]string{"x": evil}); got != evil+"\n" {
		t.Fatalf("nested sh ICEBATH_X output = %q, want %q", got, evil+"\n")
	}
	if _, err := os.Stat(pwn); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("nested injection created %s", pwn)
	}

	if got := run(`printf '%s' "$(printf %s {x})"`, map[string]string{"x": "a  b *"}); got != "a  b *" {
		t.Fatalf("command substitution output = %q, want %q", got, "a  b *")
	}

	if got := run(`printf '%s' "{x}_tail"`, map[string]string{"x": evil}); got != evil+"_tail" {
		t.Fatalf("quoted suffix output = %q, want %q", got, evil+"_tail")
	}

	if got := run(`printf '%s' "{x}0.wav"`, map[string]string{"x": evil}); got != evil+"0.wav" {
		t.Fatalf("quoted digit suffix output = %q, want %q", got, evil+"0.wav")
	}
}

func TestRenderShellExactQuoteContexts(t *testing.T) {
	posixCmd, posixEnv, err := renderShellForOS(
		`say -i {input_path} -v '{voice}' -m "{model}_v2" -o "{output_dir}0.wav" --key ${API_KEY} "$(cat {input_path})"`,
		map[string]string{
			"input_path": "/tmp/$(touch pwned).txt",
			"voice":      "a'b",
			"model":      `model-a"x`,
			"output_dir": "/tmp/out",
		},
		"linux",
	)
	if err != nil {
		t.Fatalf("POSIX render failed: %v", err)
	}
	want := `say -i "${__ICEBATH_ARG_0}" -v '` + `'"${__ICEBATH_ARG_1}"'` + `' -m "${__ICEBATH_ARG_2}_v2" -o "${__ICEBATH_ARG_3}0.wav" --key ${API_KEY} "$(cat "${__ICEBATH_ARG_4}")"`
	if posixCmd != want {
		t.Fatalf("POSIX shell template = %q, want %q", posixCmd, want)
	}
	if posixEnv["__ICEBATH_ARG_0"] != "/tmp/$(touch pwned).txt" || posixEnv["ICEBATH_VOICE"] != "a'b" || posixEnv["ICEBATH_MODEL"] != `model-a"x` {
		t.Fatalf("unexpected POSIX environment: %v", posixEnv)
	}

	winCmd, winEnv, err := renderShellForOS(`tool {input_path} "{output_path}"`, map[string]string{
		"input_path":  `C:\Users\sample\clip&calc.exe|%USERNAME%.wav`,
		"output_path": `C:\Users\sample\out\`,
	}, "windows")
	if err != nil {
		t.Fatalf("Windows render failed: %v", err)
	}
	if winCmd != `tool "%__ICEBATH_ARG_0%" "%__ICEBATH_ARG_1%"` {
		t.Fatalf("unexpected Windows shell template: %q", winCmd)
	}
	if winEnv["__ICEBATH_ARG_1"] != `C:\Users\sample\out\\` || winEnv["ICEBATH_OUTPUT_PATH"] != `C:\Users\sample\out\` {
		t.Fatalf("unexpected Windows environment: %v", winEnv)
	}
}

func envSlice(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

func TestPosixPlace(t *testing.T) {
	cases := []struct {
		name     string
		template string
		want     place
	}{
		{name: "bare", template: "cmd {x}", want: placeBare},
		{name: "double quotes", template: `cmd "{x}"`, want: placeDouble},
		{name: "single quotes", template: "cmd '{x}'", want: placeSingle},
		{name: "ansi quotes", template: "cmd $'{x}'", want: placeAnsi},
		{name: "command substitution in double quotes", template: `cmd "$(printf %s {x})"`, want: placeBare},
		{name: "backquotes", template: "cmd `printf %s {x}`", want: placeBare},
		{name: "parameter expansion bare", template: `cmd ${v:-{x}}`, want: placeBare},
		{name: "parameter expansion double", template: `cmd "${v:-{x}}"`, want: placeDouble},
		{name: "arithmetic expansion", template: `cmd $(( {x} + 1 ))`, want: placeDouble},
		{name: "after comment holding quote", template: "echo ok # 'unclosed\ncmd {x}", want: placeBare},
		{name: "here-string", template: "cat <<< {x}", want: placeBare},
		{name: "here-doc plain delimiter", template: "cat <<EOF\n{x}\nEOF", want: placeDouble},
		{name: "here-doc quoted delimiter", template: "cat <<'EOF'\n{x}\nEOF", want: placeLiteral},
		{name: "here-doc strip tabs", template: "cat <<-EOF\n\t{x}\n\tEOF", want: placeDouble},
		{name: "two here-docs on one line second quoted", template: "cmd <<A <<'B'\nfirst\nA\n{x}\nB", want: placeLiteral},
		{name: "after here-doc end line", template: "cat <<'EOF'\nbody\nEOF\ncmd {x}", want: placeBare},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			at := strings.Index(tc.template, "{x}")
			if at < 0 {
				t.Fatalf("missing {x} marker in %q", tc.template)
			}
			if got := posixPlace(tc.template, at); got != tc.want {
				t.Errorf("posixPlace(%q, %d) = %v, want %v", tc.template, at, got, tc.want)
			}
		})
	}
}

func TestRenderShellWindowsAndErrors(t *testing.T) {
	// Refuse double quote, CR, and LF on Windows with *ValueError naming the placeholder.
	for _, bad := range []string{`a"b`, "a\rb", "a\nb"} {
		_, _, err := renderShellForOS(`tool {voice}`, map[string]string{"voice": bad}, "windows")
		ve, ok := errors.AsType[*ValueError](err)
		if !ok || ve.Name != "voice" {
			t.Fatalf("renderShellForOS(windows, %q) = %v, want *ValueError for voice", bad, err)
		}
	}

	// Refuse NUL bytes on both POSIX and Windows.
	for _, goos := range []string{"linux", "windows"} {
		_, _, err := renderShellForOS(`tool {input_path}`, map[string]string{"input_path": "a\x00b"}, goos)
		ve, ok := errors.AsType[*ValueError](err)
		if !ok || ve.Name != "input_path" {
			t.Fatalf("renderShellForOS(%s, NUL) = %v, want *ValueError for input_path", goos, err)
		}
	}

	// Refuse POSIX placeholder inside quoted here-document with *ValueError.
	_, _, err := renderShellForOS("cat <<'EOF'\n{voice}\nEOF", map[string]string{"voice": "v"}, "linux")
	if ve, ok := errors.AsType[*ValueError](err); !ok || ve.Name != "voice" {
		t.Fatalf("quoted heredoc error = %v, want *ValueError for voice", err)
	}

	// T167: Windows empty values must not leave literal %__ICEBATH_ARG_N% in command line.
	cmd, env, err := renderShellForOS(`tool {speed} "{model}" "pre-{voice}-post"`, map[string]string{
		"speed": "",
		"model": "",
		"voice": "",
	}, "windows")
	if err != nil {
		t.Fatalf("Windows empty values failed: %v", err)
	}
	if want := `tool "" "" "pre--post"`; cmd != want {
		t.Fatalf("Windows empty values cmd = %q, want %q", cmd, want)
	}
	for k := range env {
		if strings.HasPrefix(k, "__ICEBATH_ARG_") {
			t.Errorf("empty value should not bind %s in env: %v", k, env)
		}
	}
	if env["ICEBATH_SPEED"] != "" || env["ICEBATH_MODEL"] != "" || env["ICEBATH_VOICE"] != "" {
		t.Errorf("unexpected stable env vars for empty values: %v", env)
	}

	// Trailing backslashes: doubled when unquoted or immediately before closing quote, preserved in ICEBATH_P.
	cmd, env, err = renderShellForOS(`tool {p}`, map[string]string{"p": `C:\dir\`}, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if cmd != `tool "%__ICEBATH_ARG_0%"` || env["__ICEBATH_ARG_0"] != `C:\dir\\` || env["ICEBATH_P"] != `C:\dir\` {
		t.Fatalf("unquoted trailing slash = (%q, %v)", cmd, env)
	}

	cmd, env, err = renderShellForOS(`tool "{p}" "{p}tail"`, map[string]string{"p": `C:\dir\`}, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if cmd != `tool "%__ICEBATH_ARG_0%" "%__ICEBATH_ARG_1%tail"` {
		t.Fatalf("quoted trailing slash cmd = %q", cmd)
	}
	if env["__ICEBATH_ARG_0"] != `C:\dir\\` {
		t.Errorf("before closing quote __ICEBATH_ARG_0 = %q, want doubled backslash", env["__ICEBATH_ARG_0"])
	}
	if env["__ICEBATH_ARG_1"] != `C:\dir\` {
		t.Errorf("mid-quote __ICEBATH_ARG_1 = %q, want single backslash", env["__ICEBATH_ARG_1"])
	}

	// Caret-escaped quote is unquoted in cmd.exe.
	cmd, _, err = renderShellForOS(`tool ^"{p}`, map[string]string{"p": "val"}, "windows")
	if err != nil {
		t.Fatal(err)
	}
	if cmd != `tool ^""%__ICEBATH_ARG_0%"` {
		t.Fatalf("caret-escaped quote cmd = %q, want %q", cmd, `tool ^""%__ICEBATH_ARG_0%"`)
	}
}

func TestRenderShellRejectsUnknownPlaceholders(t *testing.T) {
	values := map[string]string{"input_path": "/tmp/in.txt", "output_path": "/tmp/out.mp3"}

	for _, tc := range []struct {
		template string
		wantName string
	}{
		{template: `say -i {inptu_path} -o {output_path}`, wantName: "inptu_path"},
		{template: `say -i {{language}} -o {output_path}`, wantName: "language"},
	} {
		_, _, err := renderShellForOS(tc.template, values, "linux")
		ve, ok := errors.AsType[*ValueError](err)
		if !ok || ve.Name != tc.wantName {
			t.Fatalf("renderShellForOS(%q) = %v, want *ValueError naming %q", tc.template, err, tc.wantName)
		}
		if !strings.Contains(err.Error(), "{input_path}") || !strings.Contains(err.Error(), "{output_path}") {
			t.Errorf("error %q should list accepted placeholders", err.Error())
		}
	}

	// Shell parameter references like ${api_key} are not mistaken for template placeholders.
	if _, _, err := renderShellForOS(`say -i {input_path} -k "${api_key}"`, values, "linux"); err != nil {
		t.Fatalf("shell var ${api_key} was rejected: %v", err)
	}
}

func TestShellCommandConstruction(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell argument check runs on Unix")
	}
	cmd := shell("echo hi")
	if len(cmd.Args) < 3 || cmd.Args[len(cmd.Args)-2] != "-c" || cmd.Args[len(cmd.Args)-1] != "echo hi" {
		t.Fatalf("POSIX shell Args = %q, want ending in [-c echo hi]", cmd.Args)
	}
}

func TestOutputCapsStdoutAndKeepsStderrTail(t *testing.T) {
	poke := make(chan struct{}, 1)
	overflow := make(chan struct{}, 1)
	stdout := &output{limit: 5, poke: poke, overflow: overflow}
	_, _ = stdout.Write([]byte("abc"))
	if stdout.overflowed() || stdout.text() != "abc" {
		t.Fatalf("stdout before cap = (%q, overflow=%v), want (abc, false)", stdout.text(), stdout.overflowed())
	}
	_, _ = stdout.Write([]byte("defgh"))
	if !stdout.overflowed() || stdout.text() != "abcde" {
		t.Fatalf("stdout past cap = (%q, overflow=%v), want (abcde, true)", stdout.text(), stdout.overflowed())
	}
	select {
	case <-overflow:
	default:
		t.Fatal("stdout overflow channel did not signal")
	}

	stderr := &output{limit: 4, keepTail: true, poke: poke}
	_, _ = stderr.Write([]byte("ab"))
	_, _ = stderr.Write([]byte("cde"))
	if got := stderr.text(); got != "bcde" {
		t.Fatalf("stderr ring after partial wrap = %q, want bcde", got)
	}
	_, _ = stderr.Write([]byte("fg"))
	_, _ = stderr.Write([]byte("hi"))
	if got := stderr.text(); got != "fghi" {
		t.Fatalf("stderr ring after full wrap = %q, want fghi", got)
	}
	_, _ = stderr.Write([]byte("123456"))
	if got := stderr.text(); got != "3456" {
		t.Fatalf("stderr ring after oversized write = %q, want 3456", got)
	}
}

func TestShellTemplateAbsoluteLimitKillsChattyCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell loop test runs on Unix")
	}
	sp, cfg := testSpeechHost(t)
	job := sp.Job(cfg)
	timeout := 40 * time.Millisecond
	_, stderr, err := job.ShellTemplate(context.Background(), `while echo tick >&2; do :; done`, nil, timeout, nil, "test-chatty")
	timed, ok := errors.AsType[*TimeoutError](err)
	if !ok {
		t.Fatalf("ShellTemplate(chatty) err = %v, want *TimeoutError", err)
	}
	if !timed.Total {
		t.Fatalf("TimeoutError.Total = false, want true (%v)", timed)
	}
	if want := timeout * commandTotalFactor; timed.Timeout != want {
		t.Fatalf("TimeoutError.Timeout = %v, want %v", timed.Timeout, want)
	}
	if len(stderr) > commandStderrCap {
		t.Fatalf("stderr length = %d, exceeds cap %d", len(stderr), commandStderrCap)
	}
}

func TestShellTemplateCapsStdoutAndKillsExcessiveCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell loop test runs on Unix")
	}
	sp, cfg := testSpeechHost(t)
	job := sp.Job(cfg)
	const capBytes = 128
	stdout, _, err := job.runShell(context.Background(), `while echo 0123456789abcdef; do :; done`, nil, 5*time.Second, nil, "test-stdout-cap", capBytes)
	exited, ok := errors.AsType[*ExitError](err)
	if !ok {
		t.Fatalf("runShell(excessive stdout) err = %v, want *ExitError", err)
	}
	if len(stdout) != capBytes {
		t.Fatalf("stdout length = %d, want %d", len(stdout), capBytes)
	}
	if detail := exited.Detail(); !strings.Contains(detail, "exceeded") || !strings.Contains(detail, "128") {
		t.Fatalf("ExitError.Detail() = %q, want message noting output exceeded limit", detail)
	}
}
