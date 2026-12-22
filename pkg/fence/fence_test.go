package fence

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// shellCmd returns a portable shell command running unixScript on Unix or winScript on Windows.
func shellCmd(unixScript, winScript string) *exec.Cmd {
	if runtime.GOOS == "windows" {
		return exec.Command("cmd", "/c", winScript)
	}
	return exec.Command("/bin/sh", "-c", unixScript)
}

// withUnarmed temporarily resets kept.armed to false (requiring no kept paths) and restores it on cleanup.
func withUnarmed(t *testing.T, fn func()) {
	t.Helper()
	kept.Lock()
	wasArmed := kept.armed
	kept.armed = false
	kept.Unlock()
	defer func() {
		kept.Lock()
		kept.armed = wasArmed
		kept.Unlock()
	}()
	fn()
}

// Verify Keep tracks the union of owners, ignores relative and duplicate paths, leaves Stamp unchanged
// when the union is unchanged, and behaves as a no-op before arm.
func TestKeepUnionAndStamp(t *testing.T) {
	dir := t.TempDir()
	p1 := filepath.Join(dir, "one")
	p2 := filepath.Join(dir, "two")
	t.Cleanup(func() {
		Keep("a", nil)
		Keep("b", nil)
	})

	withUnarmed(t, func() {
		Keep("a", []string{p1, p1, "relative/path"})
		if got := Kept(); got != nil {
			t.Fatalf("Kept() before arm = %v, want nil", got)
		}
		if got := Read().Paths; got != 1 {
			t.Fatalf("Read().Paths before arm = %d, want 1", got)
		}
		cmd := shellCmd("printf ok", "echo ok")
		out, err := Output(cmd)
		if err != nil || strings.TrimSpace(string(out)) != "ok" {
			t.Fatalf("unarmed Output = %q, %v; want ok", out, err)
		}
		Keep("a", nil)
	})

	arm()
	Keep("a", []string{p1, p1, "relative/path"})
	Keep("b", []string{p2})
	if got := Read().Paths; got != 2 {
		t.Fatalf("Read().Paths = %d, want 2", got)
	}
	if got := Kept(); !slices.Equal(got, []string{p1, p2}) {
		t.Fatalf("Kept() = %v, want [%s %s]", got, p1, p2)
	}
	stamp := Stamp()
	Keep("b", []string{p2, p2})
	if got := Stamp(); got != stamp {
		t.Fatalf("Stamp changed on identical set: %d -> %d", stamp, got)
	}
	Keep("a", nil)
	if got := Read().Paths; got != 1 {
		t.Fatalf("Read().Paths after removing owner a = %d, want 1", got)
	}
	if got := Kept(); !slices.Equal(got, []string{p2}) {
		t.Fatalf("Kept() after removing owner a = %v, want [%s]", got, p2)
	}
	// Overlapping owners keep shared paths until all owners release them.
	Keep("a", []string{p1, p2})
	Keep("b", nil)
	if got := Read().Paths; got != 2 {
		t.Fatalf("Read().Paths with overlapping owner a remaining = %d, want 2", got)
	}
	Keep("a", nil)
	if got := Read().Paths; got != 0 {
		t.Fatalf("Read().Paths after removing all owners = %d, want 0", got)
	}
}

// Verify arm applies paths kept beforehand and advances Stamp/Moved on non-live mechanisms.
func TestArmAdvancesStampForPreKeptPaths(t *testing.T) {
	p1 := filepath.Join(t.TempDir(), "pre")
	t.Cleanup(func() { Keep("pre-arm", nil) })

	withUnarmed(t, func() {
		stamp := Stamp()
		ch := Moved(stamp)
		Keep("pre-arm", []string{p1})
		if got := Stamp(); got != stamp {
			t.Fatalf("unarmed Keep changed Stamp: %d -> %d", stamp, got)
		}
		arm()
		mode := Read().Mode
		if mode == Landlock || mode == Sandbox {
			select {
			case <-ch:
			default:
				t.Fatal("arm did not close Moved channel for pre-kept paths under non-live mode")
			}
			if Stamp() == stamp {
				t.Fatal("arm did not advance Stamp for pre-kept paths under non-live mode")
			}
		}
		Keep("pre-arm", nil)
	})
}

// Verify Moved closes when the kept union changes under non-live mechanisms and stays open under live ones.
func TestMovedFiresOnChange(t *testing.T) {
	arm()
	dir := t.TempDir()
	p1 := filepath.Join(dir, "one")
	p2 := filepath.Join(dir, "two")
	t.Cleanup(func() { Keep("moved", nil) })

	Keep("moved", []string{p1})
	mode := Read().Mode
	stamp := Stamp()
	ch := Moved(stamp)
	select {
	case <-ch:
		t.Fatal("Moved closed before any change")
	default:
	}

	Keep("moved", []string{p1, p2})
	if mode == Landlock || mode == Sandbox {
		select {
		case <-ch:
		default:
			t.Fatal("Moved did not close after kept union changed under non-live mode")
		}
		if Stamp() == stamp {
			t.Fatal("Stamp did not change after kept union changed under non-live mode")
		}
		select {
		case <-Moved(stamp):
		default:
			t.Fatal("Moved(oldStamp) was not immediately closed")
		}
		return
	}
	if Stamp() != stamp {
		t.Fatalf("Stamp changed under live mode %q: %d -> %d", mode, stamp, Stamp())
	}
	select {
	case <-ch:
		t.Fatalf("Moved closed unexpectedly under live mode %q", mode)
	default:
	}
}

// Verify Output and CombinedOutput match os/exec semantics for stdout, stderr capture on exit errors, and preset writers.
func TestOutputAndCombinedOutput(t *testing.T) {
	out, err := Output(shellCmd("printf hello", "echo hello"))
	if err != nil || strings.TrimSpace(string(out)) != "hello" {
		t.Fatalf("Output = %q, %v; want hello", out, err)
	}

	var buf strings.Builder
	preset := shellCmd("true", "ver")
	preset.Stdout = &buf
	if _, err := Output(preset); err == nil {
		t.Fatal("Output accepted a command with Stdout already set")
	}

	_, err = Output(shellCmd("printf boom >&2; exit 2", "echo boom 1>&2 & exit /b 2"))
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || !strings.Contains(string(exitErr.Stderr), "boom") {
		t.Fatalf("Output exit error = %v (stderr %q); want ExitError containing boom", err, func() string {
			if exitErr != nil {
				return string(exitErr.Stderr)
			}
			return ""
		}())
	}

	combined, err := CombinedOutput(shellCmd("printf out; printf err >&2", "echo out& echo err 1>&2"))
	if err != nil || !strings.Contains(string(combined), "out") || !strings.Contains(string(combined), "err") {
		t.Fatalf("CombinedOutput = %q, %v; want both out and err", combined, err)
	}

	presetOut := shellCmd("true", "ver")
	presetOut.Stdout = &buf
	if _, err := CombinedOutput(presetOut); err == nil {
		t.Fatal("CombinedOutput accepted a command with Stdout already set")
	}
	presetErr := shellCmd("true", "ver")
	presetErr.Stderr = &buf
	if _, err := CombinedOutput(presetErr); err == nil {
		t.Fatal("CombinedOutput accepted a command with Stderr already set")
	}
}

// Verify Arming reads and enforces nothing on any platform, Read gathers the handed-over paths once without enforcing them,
// and Hold enforces them without gathering again.
func TestArmingReadAndHoldPolicy(t *testing.T) {
	p1 := filepath.Join(t.TempDir(), "armed-path")
	t.Cleanup(func() {
		Close()
		Keep("arming-test", nil)
	})

	withUnarmed(t, func() {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		gathered := 0
		Arming(ctx, func() {
			gathered++
			Keep("arming-test", []string{p1})
		})
		if gathered != 0 || armed() {
			t.Fatalf("Arming ran keep %d times and armed = %v, want nothing read and nothing enforced", gathered, armed())
		}
		if got := Read().Paths; got != 1 {
			t.Fatalf("Read().Paths after Arming = %d, want 1", got)
		}
		if got := Read().Paths; got != 1 || gathered != 1 {
			t.Fatalf("second Read().Paths = %d after keep ran %d times, want 1 path gathered once", got, gathered)
		}
		if armed() {
			t.Fatal("Read enforced protection, want it only gathered")
		}
		Hold()
		if !armed() || gathered != 1 {
			t.Fatalf("Hold left armed = %v after keep ran %d times, want protection enforced on the paths gathered once", armed(), gathered)
		}
		if got := Kept(); !slices.Equal(got, []string{p1}) {
			t.Fatalf("Kept() after Hold = %v, want %v", got, []string{p1})
		}
		Close()
		if armed() {
			t.Fatal("Close left protection enforced")
		}
		Keep("arming-test", nil)
	})
}
