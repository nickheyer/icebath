package tools

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
)

// TestNotUsableTrimsLikeUpstream verifies that notUsable strips ANSI sequences and whitespace (including U+001C-U+001F) and caps lines at 200 chars.
func TestNotUsableTrimsLikeUpstream(t *testing.T) {
	for _, c := range []struct{ output, want string }{
		{"\x1b[31mnpm ERR!\x1b[0m could not determine executable to run\n", "npx not usable: npm ERR! could not determine executable to run"},
		{"\x1c\x1d \n\x1e  \x1b]0;title\x07  first error \x1f\nsecond", "npx not usable: first error"},
		{"\u0085 banner\r\nnext", "npx not usable: banner"},
		{"\x1f\x1f", "npx not usable: "},
		{"", "npx not usable: "},
		{strings.Repeat("x", 250), "npx not usable: " + strings.Repeat("x", 200)},
		{strings.Repeat("é", 201) + "\nnext", "npx not usable: " + strings.Repeat("é", 200)},
	} {
		if got := notUsable("npx", c.output); got != c.want {
			t.Errorf("for %q the message is %q, want %q", c.output, got, c.want)
		}
	}
}

// TestIntroducedComparesStrippedLines verifies that introduced matches trimmed lines and preserves order.
func TestIntroducedComparesStrippedLines(t *testing.T) {
	before := "a.go:1: unused x\n\x1c  a.go:2: bad y \x1f\n"
	after := "  a.go:1: unused x\x1f\na.go:3: new z \na.go:2: bad y\n\n\x1e\na.go:4: also new\n"
	if got, want := introduced(before, after), []string{"a.go:3: new z ", "a.go:4: also new"}; !slices.Equal(got, want) {
		t.Fatalf("the new lines are %q, want %q", got, want)
	}
	if got := introduced(after, after); len(got) != 0 {
		t.Fatalf("an unchanged output reports %q as new", got)
	}
	if got, want := introduced("", "\n only\x1d"), []string{" only"}; !slices.Equal(got, want) {
		t.Fatalf(`introduced("", ...) = %q, want %q`, got, want)
	}
}

// TestManagedLintKillsDescendantHoldingPipeAndDrainsOversizedOutput verifies that runManagedLint enforces its timeout when a
// background descendant holds stdout after the direct child exits, and drains output exceeding 1 MiB instead of timing out.
func TestManagedLintKillsDescendantHoldingPipeAndDrainsOversizedOutput(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell descendant pipe test requires Unix")
	}
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "bg.pid")
	started := time.Now()
	got := runManagedLint(t.Context(), "/bin/sh", []string{"-c", "sleep 120 & echo $! > " + quote(pidFile) + "; exit 0"},
		dir, os.Environ(), "node", 300*time.Millisecond)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Fatalf("runManagedLint blocked for %v, want return near 300ms timeout", elapsed)
	}
	if got.code != 124 || !strings.Contains(got.output, "timed out") {
		t.Fatalf("descendant pipe run = %+v, want exit 124 timeout", got)
	}
	rawPID, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("read descendant pid: %v", err)
	}
	bgPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil {
		t.Fatalf("parse descendant pid %q: %v", string(rawPID), err)
	}
	if terminal.Running(bgPID) {
		t.Fatalf("background descendant pid %d is still running after managed lint timeout", bgPID)
	}

	// Oversized output (>1 MiB) drains cleanly and reports the size limit rather than blocking until timeout.
	big := runManagedLint(t.Context(), "/bin/sh", []string{"-c", "dd if=/dev/zero bs=1024 count=1100 2>/dev/null | tr '\\000' 'a'"},
		dir, os.Environ(), "tsc", 5*time.Second)
	if big.code != 1 || big.output != "tsc output exceeded 1 MiB" {
		t.Fatalf("oversized output run = %+v, want code 1 and size limit message", big)
	}
}
