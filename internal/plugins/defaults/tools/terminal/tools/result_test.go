package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	toolsconfig "github.com/lotekrelay/icebath/v2/internal/tools/config"
)

// leased returns a local backend lease for testing.
func leased() *terminal.Lease {
	return &terminal.Lease{Backend: terminal.Backend{Name: "local"}}
}

// reading unmarshals a terminal result JSON payload.
func reading(t *testing.T, raw string) result {
	t.Helper()
	var out result
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		t.Fatalf("terminal result %q is not valid JSON: %v", raw, err)
	}
	return out
}

// TestNoFragmentOfAHeldValueSurvivesTheOutputCap verifies that secrets are redacted before truncation
// so no 4-character fragment survives across padding offsets.
func TestNoFragmentOfAHeldValueSurvivesTheOutputCap(t *testing.T) {
	r, cfg := sudoing(t)
	if err := cfg.Set(toolsconfig.OutputMaxBytes, 2000); err != nil {
		t.Fatal(err)
	}
	const typed = "Hunter2-typed-sudo-pw"
	terminal.PublishSudo(cfg.Profile(), typed)
	for _, pad := range []int{0, 7, 14} {
		output := strings.Repeat(".", pad) + strings.Repeat(typed, 300)
		out := reading(t, r.finish(context.Background(), calling(cfg, "s1"), leased(), request{}, `sudo true; read -r pw; printf %s "$pw"`, "", "",
			&terminal.Result{Output: output}))
		if !strings.Contains(out.Output, "TRUNCATED") {
			t.Fatalf("output padded by %d was not truncated: %q", pad, out.Output)
		}
		for i := 0; i+4 <= len(typed); i++ {
			if strings.Contains(out.Output, typed[i:i+4]) {
				t.Fatalf("output padded by %d leaked password fragment %q: %q", pad, typed[i:i+4], out.Output)
			}
		}
	}
}

// TestSignalsOfTheCaptureReachTheSudoNotes verifies that pre-redaction sudo failure signals trigger
// cache clearing and auth failure flags even when the visible output is redacted.
func TestSignalsOfTheCaptureReachTheSudoNotes(t *testing.T) {
	r, cfg := sudoing(t)
	r.host.SetSudoPassword(cfg, "s2", "attempt")
	terminal.PublishSudo(cfg.Profile(), "attempt")
	const rejection = "sudo: 1 incorrect password attempt"
	res := &terminal.Result{Output: terminal.Exact(cfg.Profile(), rejection), Code: 1, Signals: []string{rejection}}
	out := reading(t, r.finish(context.Background(), calling(cfg, "s2"), leased(), request{}, "sudo true", "", "", res))
	if !out.SudoAuthFailed || !out.SudoCacheCleared {
		t.Errorf("pre-redaction rejection gave sudo_auth_failed=%v, sudo_cache_cleared=%v", out.SudoAuthFailed,
			out.SudoCacheCleared)
	}
	if kept := r.host.SudoPassword(cfg, "s2"); kept != "" {
		t.Errorf("session retained rejected password %q", kept)
	}
	if strings.Contains(out.Output, rejection) {
		t.Errorf("output exposed unredacted rejection: %q", out.Output)
	}
}

// TestOutputLimitWithNoPositiveCountKeepsTheDefault verifies that a non-positive output limit falls back to 50,000 chars.
func TestOutputLimitWithNoPositiveCountKeepsTheDefault(t *testing.T) {
	r, cfg := sudoing(t)
	if err := cfg.Set(toolsconfig.OutputMaxBytes, 0); err != nil {
		t.Fatal(err)
	}
	if limit := outputLimit(cfg); limit != defaultOutputLimit {
		t.Fatalf("outputLimit(0) = %d, want %d", limit, defaultOutputLimit)
	}
	output := strings.Repeat("line of output\n", 4000)
	out := reading(t, r.finish(context.Background(), calling(cfg, "s1"), leased(), request{}, "cat build.log", "", "",
		&terminal.Result{Output: output}))
	if !strings.Contains(out.Output, "TRUNCATED: 10,000 chars omitted out of 60,000 total") {
		t.Errorf("60,000-char output under limit 0 had len=%d around %q", len(out.Output),
			out.Output[min(len(out.Output), 19_950):min(len(out.Output), 20_100)])
	}
}

// TestExitNotesNameSignalsAndHarmlessCodes verifies the notes on how a command exited: a signal with a note, a signal known only by
// name, a signal past the name table, a shell's 128+n exit code, and exit codes that are harmless for the last command on a line.
func TestExitNotesNameSignalsAndHarmlessCodes(t *testing.T) {
	for code, want := range map[int]string{
		-9:  "Command terminated by signal 9: SIGKILL, often the kernel OOM killer on memory exhaustion, or an explicit kill -9",
		-2:  "",
		-10: "Command terminated by SIGUSR1 (signal 10)",
		-40: "Command terminated by signal 40 (signal 40)",
		139: "Exit code 139 usually means the command was terminated by signal 11: SIGSEGV (segmentation fault: the program crashed)",
		153: "Exit code 153 usually means the command was terminated by signal 25: SIGXFSZ (file size limit exceeded)",
		154: "",
		130: "",
		100: "",
	} {
		if got := signalExit(code); got != want {
			t.Errorf("signalExit(%d) = %q, want %q", code, got, want)
		}
	}
	for _, c := range []struct {
		command string
		code    int
		want    string
	}{
		{"grep -q x file", 1, "No matches found (not an error)"},
		{"cd src && FOO=1 /usr/bin/diff a b", 1, "Files differ (expected, not an error)"},
		{"curl -fsS https://example.invalid", 6, "Could not resolve host"},
		{"grep -q x file", 2, ""},
		{"make", 1, ""},
		{"grep -q x file", 0, ""},
	} {
		if got := exitMeaning(c.command, c.code); got != c.want {
			t.Errorf("exitMeaning(%q, %d) = %q, want %q", c.command, c.code, got, c.want)
		}
	}
}

// TestFailureHintsReadTheOutputBeforeTheExitCode verifies that a failed command's hint comes from the first output pattern it matches,
// with the captured name put in, from the wrapper's failed cd on exit 126, and from the exit code when no pattern matches.
func TestFailureHintsReadTheOutputBeforeTheExitCode(t *testing.T) {
	for _, c := range []struct {
		code   int
		output string
		prefix string
	}{
		{127, "bash: python: command not found", "This system has no bare `python`. Use `python3`"},
		{127, "bash: line 3: pip: command not found", "This system has no bare `pip`. Use `pip3`"},
		{127, "sh: 1: rgx: command not found", "`rgx` is not installed or not on PATH. Verify with `which rgx`"},
		{1, "Traceback (most recent call last):\nModuleNotFoundError: No module named 'yaml'", "Python cannot import 'yaml'. Most often"},
		{1, "fatal: destination path 'repo' already exists and is not an empty directory.", "'repo' already exists, so retrying"},
		{126, "/bin/bash: line 1: cd: /gone: No such file or directory\n",
			"The command never ran: icebath could not enter its working directory /gone (No such file or directory) before running it"},
		{137, "", "Exit 137: the process was SIGKILLed"},
		{124, "still running", "Exit 124: the command hit its timeout. Raise timeout= (foreground max 600s)"},
	} {
		if got := failureHint(c.code, c.output, 600); !strings.HasPrefix(got, c.prefix) {
			t.Errorf("failureHint(%d, %q) = %q, want a hint starting %q", c.code, c.output, got, c.prefix)
		}
	}
	if got := failureHint(2, "nothing recognizable", 600); got != "" {
		t.Errorf("failureHint for unrecognized output and exit 2 = %q, want an empty hint", got)
	}
}

// TestMaskedSuccessNamesThePipeOrFallbackThatHidTheFailure verifies that a zero exit with failure output is flagged when a trailing
// output consumer or a || fallback set the exit code, and never for a read-only command, clean output or a line without either.
func TestMaskedSuccessNamesThePipeOrFallbackThatHidTheFailure(t *testing.T) {
	for _, c := range []struct {
		command, output, want string
	}{
		{"make test | tail -n 20", "ok\nFAILED: build step\n", maskingNotes[0]},
		{"make test || true", "npm ERR! missing script: test", maskingNotes[1]},
		{"cargo build || echo done", "error: could not compile `app`", maskingNotes[1]},
		{"make test || make retry", "FAILED: build step", ""},
		{"grep -r FAILED: . | head", "FAILED: x", ""},
		{"make test | tail", "all good", ""},
		{"make test", "FAILED: x", ""},
	} {
		if got := maskedSuccess(c.command, c.output); got != c.want {
			t.Errorf("maskedSuccess(%q, %q) = %q, want %q", c.command, c.output, got, c.want)
		}
	}
}
