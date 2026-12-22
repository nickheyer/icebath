//go:build linux

package fence

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// realTempDir returns t.TempDir() with symlinks resolved so paths match Keep's precondition.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return dir
}

// Verify started children (including detached double-forked sessions) cannot write or rename kept
// paths, can write sibling files, preserve UID/cwd/PID, and can run ssh -G under namespace mode.
func TestStartedChildCannotWriteKept(t *testing.T) {
	arm()
	mode := Read().Mode
	if mode == None {
		t.Skip("no Linux fence mechanism available: " + Read().Why)
	}
	dir := realTempDir(t)
	keptDir := filepath.Join(dir, "kept")
	keptFile := filepath.Join(keptDir, "file")
	beside := filepath.Join(dir, "beside")
	newFile := filepath.Join(dir, "new")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptFile, []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(beside, []byte("free"), 0o600); err != nil {
		t.Fatal(err)
	}
	Keep("linux-basic", []string{keptDir})
	t.Cleanup(func() { Keep("linux-basic", nil) })

	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", keptFile)); err == nil {
		t.Fatal("child wrote to kept file")
	}
	if got, _ := os.ReadFile(keptFile); string(got) != "original" {
		t.Fatalf("kept file changed to %q", got)
	}

	// Detached double-forked descendant in a new session must stay fenced.
	detach := `(/bin/sh -c ': > "$1"' sh "$1" &) ; sleep 0.2`
	if setsid, err := exec.LookPath("setsid"); err == nil {
		_ = Run(exec.Command(setsid, "/bin/sh", "-c", detach, "sh", keptFile))
	} else {
		_ = Run(exec.Command("/bin/sh", "-c", detach, "sh", keptFile))
	}
	if got, _ := os.ReadFile(keptFile); string(got) != "original" {
		t.Fatalf("double-forked child changed kept file to %q", got)
	}

	if err := Run(exec.Command("/bin/sh", "-c", `printf ok > "$1"`, "sh", beside)); err != nil {
		t.Fatalf("child could not write sibling file: %v", err)
	}
	if got, _ := os.ReadFile(beside); string(got) != "ok" {
		t.Fatalf("sibling file = %q, want ok", got)
	}

	err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", newFile))
	switch mode {
	case Namespace:
		if err != nil {
			t.Fatalf("creating sibling file failed under Namespace mode: %v", err)
		}
	case Landlock:
		if err == nil {
			t.Fatal("creating sibling file in ancestor succeeded under Landlock mode")
		}
	}

	if err := Run(exec.Command("/bin/sh", "-c", `mv "$1" "$2"`, "sh", keptDir, filepath.Join(dir, "k2"))); err == nil {
		t.Fatal("child renamed kept directory")
	}
	if _, err := os.Stat(keptDir); err != nil {
		t.Fatalf("kept directory missing after rename attempt: %v", err)
	}

	uidOut, err := Output(exec.Command("/bin/sh", "-c", "id -u"))
	if err != nil || strings.TrimSpace(string(uidOut)) != strconv.Itoa(os.Getuid()) {
		t.Fatalf("id -u = %q, %v; want %d", uidOut, err, os.Getuid())
	}

	pwdCmd := exec.Command("/bin/sh", "-c", "pwd")
	pwdCmd.Dir = dir
	pwdOut, err := Output(pwdCmd)
	if err != nil || strings.TrimSpace(string(pwdOut)) != dir {
		t.Fatalf("pwd = %q, %v; want %s", pwdOut, err, dir)
	}

	pidCmd := exec.Command("/bin/sh", "-c", "echo $$")
	stdout, err := pidCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := Start(pidCmd); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(stdout).ReadString('\n')
	if err := pidCmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(line); got != strconv.Itoa(pidCmd.Process.Pid) {
		t.Fatalf("child $$ = %q, cmd.Process.Pid = %d", got, pidCmd.Process.Pid)
	}

	if mode == Namespace {
		if _, err := os.Stat("/usr/bin/ssh"); err == nil {
			if out, err := CombinedOutput(exec.Command("/usr/bin/ssh", "-G", "localhost")); err != nil {
				t.Fatalf("ssh -G localhost failed inside namespace: %v\n%s", err, out)
			}
		}
	}
}

// Verify Writing() remounts kept files and folders after this process replaces them by rename.
func TestOwnWriteAndRemount(t *testing.T) {
	arm()
	if Read().Mode != Namespace {
		t.Skip("requires Namespace mode")
	}
	dir := realTempDir(t)
	keptDir := filepath.Join(dir, "kept")
	keptFile := filepath.Join(keptDir, "file")
	single := filepath.Join(dir, "single")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptFile, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(single, []byte("s1"), 0o600); err != nil {
		t.Fatal(err)
	}
	Keep("linux-remount", []string{keptDir, single})
	t.Cleanup(func() { Keep("linux-remount", nil) })

	done := Writing()
	tmp1 := filepath.Join(keptDir, "file.tmp")
	if err := os.WriteFile(tmp1, []byte("v2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp1, keptFile); err != nil {
		t.Fatal(err)
	}
	tmp2 := filepath.Join(dir, "single.tmp")
	if err := os.WriteFile(tmp2, []byte("s2"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp2, single); err != nil {
		t.Fatal(err)
	}
	done()
	// Calling cleanup twice must be idempotent.
	done()

	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", keptFile)); err == nil {
		t.Fatal("child wrote replaced file inside kept directory")
	}
	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", single)); err == nil {
		t.Fatal("child wrote replaced kept regular file")
	}
	if got, _ := os.ReadFile(keptFile); string(got) != "v2" {
		t.Fatalf("keptFile = %q, want v2", got)
	}
	if got, _ := os.ReadFile(single); string(got) != "s2" {
		t.Fatalf("single = %q, want s2", got)
	}
}

// Verify a kept regular file cannot be written, removed, or renamed, and an absent kept path does not break Start.
func TestKeptFileAndAbsentPath(t *testing.T) {
	arm()
	if Read().Mode == None {
		t.Skip("no Linux fence mechanism available: " + Read().Why)
	}
	dir := realTempDir(t)
	single := filepath.Join(dir, "single")
	absent := filepath.Join(dir, "does-not-exist")
	if err := os.WriteFile(single, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}
	Keep("linux-file", []string{single, absent})
	t.Cleanup(func() { Keep("linux-file", nil) })

	for _, script := range []string{`: > "$1"`, `rm "$1"`, `mv "$1" "$1.bak"`} {
		if err := Run(exec.Command("/bin/sh", "-c", script, "sh", single)); err == nil {
			t.Fatalf("command %q succeeded on kept regular file", script)
		}
	}
	if got, _ := os.ReadFile(single); string(got) != "locked" {
		t.Fatalf("single file = %q, want locked", got)
	}
	if err := Run(exec.Command("/bin/sh", "-c", "true")); err != nil {
		t.Fatalf("Start failed with absent kept path: %v", err)
	}
}

// Verify unkeeping restores write access, including for a child already running with its cwd inside
// the kept directory (testing live unmount and lazy unmount EBUSY handling).
func TestUnkeepRestoresWrite(t *testing.T) {
	arm()
	mode := Read().Mode
	if mode == None {
		t.Skip("no Linux fence mechanism available: " + Read().Why)
	}
	dir := realTempDir(t)
	keptDir := filepath.Join(dir, "kept")
	keptFile := filepath.Join(keptDir, "file")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keptFile, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}
	Keep("linux-unkeep", []string{keptDir})
	t.Cleanup(func() { Keep("linux-unkeep", nil) })

	if mode == Namespace {
		// Start a child with its cwd inside keptDir so a non-lazy umount would fail with EBUSY.
		live := exec.Command("/bin/sh", "-c", `echo ready; read _; printf live > "$1"`, "sh", keptFile)
		live.Dir = keptDir
		in, err := live.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		out, err := live.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := Start(live); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			in.Close()
			if live.Process != nil {
				_ = live.Process.Kill()
			}
			_ = live.Wait()
		})
		if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
			t.Fatalf("child ready = %q, %v", line, err)
		}
		// Unkeep while the child still holds cwd on the read-only bind mount.
		Keep("linux-unkeep", nil)
		in.Close()
		if err := live.Wait(); err != nil {
			t.Fatalf("pre-started child could not write after unkeep: %v", err)
		}
		if got, _ := os.ReadFile(keptFile); string(got) != "live" {
			t.Fatalf("keptFile after live unkeep = %q, want live", got)
		}
	} else {
		Keep("linux-unkeep", nil)
	}

	if err := Run(exec.Command("/bin/sh", "-c", `printf after > "$1"`, "sh", keptFile)); err != nil {
		t.Fatalf("new child could not write after unkeep: %v", err)
	}
	if got, _ := os.ReadFile(keptFile); string(got) != "after" {
		t.Fatalf("keptFile = %q, want after", got)
	}
}

// Verify Elevates reports false while paths are kept under Linux isolation and true when nothing is kept.
func TestElevates(t *testing.T) {
	arm()
	if Read().Mode == None {
		t.Skip("no Linux fence mechanism available: " + Read().Why)
	}
	dir := realTempDir(t)
	if !Elevates() {
		t.Fatal("Elevates() = false with nothing kept")
	}
	Keep("linux-elev", []string{dir})
	t.Cleanup(func() { Keep("linux-elev", nil) })
	if Elevates() {
		t.Fatal("Elevates() = true while a path is kept on Linux")
	}
	Keep("linux-elev", nil)
	if !Elevates() {
		t.Fatal("Elevates() = false after unkeeping all paths")
	}
}

// Verify splitEnv withholds dynamic linker and shell-startup variables from nsenter/unshare/sh while
// preserving them for the final confined child, and handles leading-dash working directories.
func TestNamespaceIsolatesDynamicLinkerEnv(t *testing.T) {
	safe, deferred := splitEnv([]string{
		"PATH=/usr/bin",
		"LD_PRELOAD=/tmp/evil.so",
		"LD_AUDIT=/tmp/audit.so",
		"LD_LIBRARY_PATH=/tmp/libs",
		"GLIBC_TUNABLES=glibc.malloc.check=1",
		"BASH_ENV=/tmp/rc",
		"CDPATH=/tmp",
		"BASH_FUNC_cd%%=() { echo pwn; }",
		"CUSTOM=ok",
	})
	if !slices.Equal(safe, []string{"PATH=/usr/bin", "CUSTOM=ok"}) {
		t.Fatalf("safe = %v, want [PATH=/usr/bin CUSTOM=ok]", safe)
	}
	wantDeferred := []string{
		"LD_PRELOAD=/tmp/evil.so",
		"LD_AUDIT=/tmp/audit.so",
		"LD_LIBRARY_PATH=/tmp/libs",
		"GLIBC_TUNABLES=glibc.malloc.check=1",
		"BASH_ENV=/tmp/rc",
		"CDPATH=/tmp",
	}
	if !slices.Equal(deferred, wantDeferred) {
		t.Fatalf("deferred = %v, want %v", deferred, wantDeferred)
	}
	onlyDeferred, _ := splitEnv([]string{"LD_PRELOAD=/tmp/x.so"})
	if onlyDeferred == nil || len(onlyDeferred) != 0 {
		t.Fatalf("splitEnv of all-deferred env = %#v, want non-nil empty slice", onlyDeferred)
	}

	arm()
	if Read().Mode != Namespace {
		t.Skip("requires Namespace mode")
	}
	dir := realTempDir(t)
	keptDir := filepath.Join(dir, "kept")
	dashDir := filepath.Join(dir, "-dash")
	dbgDir := filepath.Join(dir, "dbg")
	for _, d := range []string{keptDir, dashDir, dbgDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	Keep("linux-env", []string{keptDir})
	t.Cleanup(func() { Keep("linux-env", nil) })

	tricky := `/tmp/a b; $(echo PWNED) "q" 's'`
	dbgPrefix := filepath.Join(dbgDir, "ld")
	cmd := exec.Command("/bin/sh", "-c", `pwd; printf '%s\n%s\n' "$LD_LIBRARY_PATH" "$CUSTOM"`)
	cmd.Dir = dashDir
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"CUSTOM=ok",
		"LD_LIBRARY_PATH=" + tricky,
		"LD_DEBUG=libs",
		"LD_DEBUG_OUTPUT=" + dbgPrefix,
	}
	out, err := Output(cmd)
	if err != nil {
		t.Fatalf("fenced command with deferred env failed: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != 3 || lines[0] != dashDir || lines[1] != tricky || lines[2] != "ok" {
		t.Fatalf("output lines = %q, want [%q %q %q]", lines, dashDir, tricky, "ok")
	}
	// If glibc wrote LD_DEBUG_OUTPUT logs, neither nsenter nor unshare should appear in them.
	matches, _ := filepath.Glob(dbgPrefix + ".*")
	for _, m := range matches {
		data, err := os.ReadFile(m)
		if err != nil {
			continue
		}
		text := string(data)
		if strings.Contains(text, "nsenter") || strings.Contains(text, "unshare") {
			t.Fatalf("LD_DEBUG leaked into nsenter/unshare:\n%s", text)
		}
	}
}

// Verify offall/off on a parent mount drops nested entries from s.bound so nested kept paths stay read-only.
func TestNamespaceOffallRetainsNestedReadOnlyMount(t *testing.T) {
	arm()
	if Read().Mode != Namespace {
		t.Skip("requires Namespace mode")
	}
	dir := realTempDir(t)
	parent := filepath.Join(dir, "a", "b")
	nested := filepath.Join(parent, "c")
	nestedFile := filepath.Join(nested, "file")
	parentBeside := filepath.Join(parent, "beside")
	if err := os.MkdirAll(nested, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(parentBeside, []byte("free"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		Keep("nested-b", nil)
		Keep("nested-c", nil)
	})

	// Keep nested child first (parent becomes an rw ancestor mount, nested becomes ro).
	Keep("nested-c", []string{nested})
	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", nestedFile)); err == nil {
		t.Fatal("nested file writable while kept")
	}
	if err := Run(exec.Command("/bin/sh", "-c", `printf p1 > "$1"`, "sh", parentBeside)); err != nil {
		t.Fatalf("parent sibling not writable when only nested child is kept: %v", err)
	}

	// Now keep parent as well: parent transitions rw -> offall -> ro while nested stays kept.
	Keep("nested-b", []string{parent})
	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", parentBeside)); err == nil {
		t.Fatal("parent sibling writable while parent is kept")
	}

	// Unkeep parent while nested stays kept: off on parent detaches nested too, so nested must be re-mounted ro.
	Keep("nested-b", nil)
	if err := Run(exec.Command("/bin/sh", "-c", `printf p2 > "$1"`, "sh", parentBeside)); err != nil {
		t.Fatalf("parent sibling not writable after unkeeping parent: %v", err)
	}
	if err := Run(exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", nestedFile)); err == nil {
		t.Fatal("nested kept file became writable after unkeeping parent mount")
	}
	if got, _ := os.ReadFile(nestedFile); string(got) != "secret" {
		t.Fatalf("nested file = %q, want secret", got)
	}
}

// Verify a Landlock lane detects newly created siblings in ancestor directories and allows writes
// inside them once rebuilt.
func TestLandlockLaneRebuildsOnNewSibling(t *testing.T) {
	v := landlockVersion()
	if v < landlockLeast {
		t.Skip("kernel lacks Landlock ABI v2+")
	}
	dir := realTempDir(t)
	keptDir := filepath.Join(dir, "kept")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	keptFile := filepath.Join(keptDir, "file")
	if err := os.WriteFile(keptFile, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}

	l1, err := openLane([]string{keptDir}, v)
	if err != nil {
		t.Skipf("Landlock unavailable in this environment: %v", err)
	}
	// Check freshness against private dir rather than shared /tmp because /tmp mtime changes during parallel test runs.
	dirMark, recorded := l1.marks[dir]
	if !recorded || dirMark != markOf(dir) {
		l1.retire()
		t.Fatalf("lane mark for private dir %s = (%+v, %v), want %+v", dir, dirMark, recorded, markOf(dir))
	}
	isolated := &lane{paths: []string{keptDir}, marks: map[string]mark{dir: dirMark}}
	if !isolated.fresh([]string{keptDir}) {
		l1.retire()
		t.Fatal("fresh lane over unchanged private ancestor reported not fresh")
	}
	if isolated.fresh([]string{filepath.Join(dir, "other")}) {
		l1.retire()
		t.Fatal("lane reported fresh for a different kept path set")
	}

	sib := filepath.Join(dir, "sib2")
	if err := os.Mkdir(sib, 0o700); err != nil {
		l1.retire()
		t.Fatal(err)
	}
	if isolated.fresh([]string{keptDir}) || l1.fresh([]string{keptDir}) {
		l1.retire()
		t.Fatal("lane stayed fresh after a new sibling appeared in ancestor directory")
	}
	l1.retire()
	<-l1.done

	l2, err := openLane([]string{keptDir}, v)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		l2.retire()
		<-l2.done
	}()
	cmd := exec.Command("/bin/sh", "-c", `printf ok > "$1"`, "sh", filepath.Join(sib, "out"))
	if err := l2.start(cmd); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child in rebuilt lane could not write inside new sibling: %v", err)
	}
	blocked := exec.Command("/bin/sh", "-c", `: > "$1"`, "sh", keptFile)
	if err := l2.start(blocked); err != nil {
		t.Fatal(err)
	}
	if err := blocked.Wait(); err == nil {
		t.Fatal("child in rebuilt lane wrote to kept file")
	}
}

// Verify retiring a Landlock lane that started a Pdeathsig child keeps its OS thread alive until
// the child exits, then exits the thread cleanly without leaking it.
func TestLandlockRetireExitsThreadAfterPinnedChild(t *testing.T) {
	v := landlockVersion()
	if v < landlockLeast {
		t.Skip("kernel lacks Landlock ABI v2+")
	}
	dir := realTempDir(t)
	keptDir := filepath.Join(dir, "kept")
	if err := os.Mkdir(keptDir, 0o700); err != nil {
		t.Fatal(err)
	}

	l, err := openLane([]string{keptDir}, v)
	if err != nil {
		t.Skipf("Landlock unavailable in this environment: %v", err)
	}
	cmd := exec.Command("/bin/sh", "-c", `echo ready; read _; echo done`)
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	in, err := cmd.StdinPipe()
	if err != nil {
		l.retire()
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		l.retire()
		t.Fatal(err)
	}
	if err := l.start(cmd); err != nil {
		l.retire()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		_ = cmd.Wait()
	})
	reader := bufio.NewReader(out)
	if line, err := reader.ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		l.retire()
		t.Fatalf("child ready = %q, %v", line, err)
	}

	// Retiring while the Pdeathsig child runs must neither kill the child early nor return immediately.
	l.retire()
	select {
	case <-l.done:
		t.Fatal("lane exited its OS thread while its Pdeathsig child was still running")
	case <-time.After(50 * time.Millisecond):
	}

	in.Close()
	line, err := reader.ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "done" {
		t.Fatalf("Pdeathsig child did not exit cleanly (got %q, %v)", line, err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child Wait error = %v", err)
	}

	select {
	case <-l.done:
	case <-time.After(2 * time.Second):
		t.Fatal("retired lane leaked its OS thread after Pdeathsig child exited")
	}
}
