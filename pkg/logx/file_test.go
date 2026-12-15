package logx

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testLinePad = "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

// formatLine formats a fixed-width numbered log line for rotation tests.
func formatLine(n int) string {
	return fmt.Sprintf("line %06d %s\n", n, testLinePad)
}

// collectNumbers reads path and all rotated backups within keep and returns how many times each line number appears.
func collectNumbers(t *testing.T, path string, keep int) map[int]int {
	t.Helper()
	files := append([]string{path}, Older(path, keep)...)
	counts := map[int]int{}
	for _, name := range files {
		data, err := os.ReadFile(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		for _, raw := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(raw)
			if trimmed == "" {
				continue
			}
			fields := strings.Fields(trimmed)
			if len(fields) != 3 || fields[0] != "line" || fields[2] != testLinePad {
				t.Fatalf("partial or malformed line in %s: %q", name, raw)
			}
			n, err := strconv.Atoi(fields[1])
			if err != nil {
				t.Fatalf("bad line number in %s: %q (%v)", name, raw, err)
			}
			counts[n]++
		}
	}
	return counts
}

// probeCollapse reports whether dir's filesystem supports collapse and returns its block size when it does.
func probeCollapse(t *testing.T, dir string) (int64, bool) {
	t.Helper()
	const probeSize = 128 * 1024
	p := filepath.Join(dir, "collapse.probe")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		f.Close()
		os.Remove(p)
	}()
	if _, err := f.Write(bytes.Repeat([]byte{'a'}, probeSize)); err != nil {
		t.Fatal(err)
	}
	cut := collapse(f, probeSize)
	if cut <= 0 {
		return 0, false
	}
	block := probeSize - cut
	if block <= 0 {
		block = 4096
	}
	return block, true
}

func TestTrimHeldOpenWithCollapse(t *testing.T) {
	dir := t.TempDir()
	block, ok := probeCollapse(t, dir)
	if !ok {
		t.Skip("filesystem does not support range collapse")
	}
	path := filepath.Join(dir, "held.log")
	writer, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	const total = 1500
	const keep = 200
	limit := max(block*2, 8192)
	done := make(chan error, 1)
	go func() {
		for i := range total {
			if _, err := writer.Write([]byte(formatLine(i))); err != nil {
				done <- err
				return
			}
			if i%8 == 0 {
				runtime.Gosched()
			}
		}
		done <- nil
	}()

	for {
		if err := Trim(path, limit, keep, true); err != nil {
			t.Fatalf("Trim failed: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("writer failed: %v", err)
			}
			goto finished
		default:
			runtime.Gosched()
		}
	}
finished:
	if err := Trim(path, limit, keep, true); err != nil {
		t.Fatalf("final Trim failed: %v", err)
	}
	if len(Older(path, keep)) == 0 {
		t.Fatal("expected at least one rotated backup")
	}
	counts := collectNumbers(t, path, keep)
	if len(counts) != total {
		t.Fatalf("collected %d unique numbers, want %d", len(counts), total)
	}
	for i := range total {
		if counts[i] != 1 {
			t.Fatalf("number %d appeared %d times, want 1", i, counts[i])
		}
	}
}

func TestTrimHeldOpenWithoutCollapse(t *testing.T) {
	prev := collapseRange
	collapseRange = func(*os.File, int64) int64 { return 0 }
	t.Cleanup(func() { collapseRange = prev })

	dir := t.TempDir()
	path := filepath.Join(dir, "held-nocollapse.log")
	writer, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	// Write a batch before the trim and verify every line written before the last look moves into .1 without duplicates.
	const firstBatch = 60
	for i := range firstBatch {
		if _, err := writer.Write([]byte(formatLine(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := Trim(path, 512, 10, true); err != nil {
		t.Fatalf("Trim failed: %v", err)
	}
	backupCounts := collectNumbers(t, numbered(path, 1), 0)
	if len(backupCounts) != firstBatch {
		t.Fatalf(".1 has %d unique lines, want %d", len(backupCounts), firstBatch)
	}
	for i := range firstBatch {
		if backupCounts[i] != 1 {
			t.Fatalf("number %d in .1 count = %d, want 1", i, backupCounts[i])
		}
	}
	if live, err := os.ReadFile(path); err != nil || len(live) != 0 {
		t.Fatalf("live file after truncate = %d bytes, err=%v; want empty", len(live), err)
	}

	// Continue writing through the same held-open descriptor while trimming repeatedly; no line may be duplicated.
	const extra = 200
	done := make(chan error, 1)
	go func() {
		for i := firstBatch; i < firstBatch+extra; i++ {
			if _, err := writer.Write([]byte(formatLine(i))); err != nil {
				done <- err
				return
			}
			if i%5 == 0 {
				runtime.Gosched()
			}
		}
		done <- nil
	}()
	for {
		if err := Trim(path, 512, 100, true); err != nil {
			t.Fatalf("concurrent Trim failed: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("writer failed: %v", err)
			}
			goto doneNoCollapse
		default:
			runtime.Gosched()
		}
	}
doneNoCollapse:
	counts := collectNumbers(t, path, 100)
	for n, seen := range counts {
		if seen != 1 {
			t.Fatalf("number %d duplicated (%d times)", n, seen)
		}
	}
	for i := range firstBatch {
		if counts[i] != 1 {
			t.Fatalf("pre-trim number %d count = %d, want 1", i, counts[i])
		}
	}
}

func TestTrimRenameWithFileWriter(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	logFile := NewFile(path, 0, 200).Within(dir)
	defer logFile.Close()

	if _, err := logFile.Write([]byte(formatLine(0))); err != nil {
		t.Fatal(err)
	}
	initialInfo, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	const total = 300
	const keep = 200
	done := make(chan error, 1)
	go func() {
		for i := 1; i < total; i++ {
			if _, err := logFile.Write([]byte(formatLine(i))); err != nil {
				done <- err
				return
			}
			if i%5 == 0 {
				runtime.Gosched()
			}
		}
		done <- nil
	}()

	for {
		if err := Trim(path, 512, keep, false); err != nil {
			t.Fatalf("Trim failed: %v", err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("File.Write failed: %v", err)
			}
			goto finished
		default:
			runtime.Gosched()
		}
	}
finished:
	// Write one final line after trimming so the writer is guaranteed to have reopened a fresh live file.
	if _, err := logFile.Write([]byte(formatLine(total))); err != nil {
		t.Fatal(err)
	}
	if len(Older(path, keep)) == 0 {
		t.Fatal("expected at least one rotated backup")
	}
	if runtime.GOOS != "windows" {
		afterInfo, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if os.SameFile(initialInfo, afterInfo) {
			t.Fatal("writer did not continue in a new file after rotation")
		}
	}
	counts := collectNumbers(t, path, keep)
	if len(counts) != total+1 {
		t.Fatalf("collected %d unique numbers, want %d", len(counts), total+1)
	}
	for i := 0; i <= total; i++ {
		if counts[i] != 1 {
			t.Fatalf("number %d appeared %d times, want 1", i, counts[i])
		}
	}
}

func TestTrimConcurrentCallRotatesOnce(t *testing.T) {
	for _, heldOpen := range []bool{false, true} {
		name := "rename"
		if heldOpen {
			name = "held"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "once.log")
			body := strings.Repeat("hello log line\n", 100)
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := range 2 {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					errs[idx] = Trim(path, 256, 3, heldOpen)
				}(i)
			}
			close(start)
			wg.Wait()
			for i, err := range errs {
				if err != nil {
					t.Fatalf("goroutine %d Trim error = %v", i, err)
				}
			}
			if _, err := os.Stat(numbered(path, 1)); err != nil {
				t.Fatalf("expected .1 backup: %v", err)
			}
			if _, err := os.Stat(numbered(path, 2)); !os.IsNotExist(err) {
				t.Fatalf("expected no .2 backup from a single rotation, stat err = %v", err)
			}
		})
	}
}

func TestCopyOutFailureLeavesLogUnchangedAndNoTempFile(t *testing.T) {
	t.Run("rename fails into non-empty directory", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "app.log")
		original := "important line 1\nimportant line 2\n"
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		to := numbered(path, 1)
		if err := os.Mkdir(to, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(to, "blocker"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		if err := copyOut(path, to); err == nil {
			t.Fatal("expected copyOut to fail when target is a non-empty directory")
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original {
			t.Fatalf("log modified after failed copyOut: got %q, want %q", got, original)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".tmp") {
				t.Fatalf("leftover temp file behind: %s", entry.Name())
			}
		}
	})

	t.Run("read-only target folder", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("read-only directory permission test requires non-root Unix")
		}
		srcDir := t.TempDir()
		roDir := t.TempDir()
		path := filepath.Join(srcDir, "app.log")
		original := "keep me\n"
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

		if err := copyOut(path, filepath.Join(roDir, "app.log.1")); err == nil {
			t.Fatal("expected copyOut to fail in read-only folder")
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original {
			t.Fatalf("log modified after failed copyOut: got %q, want %q", got, original)
		}
		entries, err := os.ReadDir(roDir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Fatalf("expected no files in read-only dir, found %d", len(entries))
		}
	})
}

func TestDrainCutBoundaries(t *testing.T) {
	simulate := func(t *testing.T, cut int64) {
		t.Helper()
		prev := collapseRange
		collapseRange = func(f *os.File, copied int64) int64 {
			data, err := os.ReadFile(f.Name())
			if err != nil {
				t.Fatalf("read during simulated collapse: %v", err)
			}
			if int64(len(data)) < cut {
				t.Fatalf("file size %d smaller than cut %d", len(data), cut)
			}
			if err := f.Truncate(0); err != nil {
				t.Fatalf("truncate during simulated collapse: %v", err)
			}
			if _, err := f.WriteAt(data[cut:], 0); err != nil {
				t.Fatalf("write during simulated collapse: %v", err)
			}
			return cut
		}
		t.Cleanup(func() { collapseRange = prev })
	}

	run := func(t *testing.T, initial string, cut int64) (live, backup string) {
		t.Helper()
		simulate(t, cut)
		dir := t.TempDir()
		livePath := filepath.Join(dir, "live.log")
		backupPath := filepath.Join(dir, "live.log.1")
		if err := os.WriteFile(livePath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backupPath, []byte(initial), 0o600); err != nil {
			t.Fatal(err)
		}
		in, err := os.OpenFile(livePath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		if err := drain(in, backupPath, int64(len(initial))); err != nil {
			t.Fatalf("drain error = %v", err)
		}
		liveBytes, err := os.ReadFile(livePath)
		if err != nil {
			t.Fatal(err)
		}
		backupBytes, err := os.ReadFile(backupPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(liveBytes), string(backupBytes)
	}

	t.Run("cut at line end blanks nothing", func(t *testing.T) {
		// Byte 10 is the '\n' terminating "beta\n".
		live, backup := run(t, "alpha\nbeta\ngamma\n", 10)
		if backup != "alpha\nbeta\n" {
			t.Fatalf("backup = %q, want %q", backup, "alpha\nbeta\n")
		}
		if live != "\ngamma\n" {
			t.Fatalf("live = %q, want %q (nothing blanked)", live, "\ngamma\n")
		}
	})

	t.Run("cut inside a line keeps the whole line in backup and blanks its tail in live", func(t *testing.T) {
		// Byte 8 falls inside "beta\n", leaving "ta\ngamma\n" in live.
		live, backup := run(t, "alpha\nbeta\ngamma\n", 8)
		if backup != "alpha\nbeta\n" {
			t.Fatalf("backup = %q, want %q", backup, "alpha\nbeta\n")
		}
		if live != "  \ngamma\n" {
			t.Fatalf("live = %q, want %q", live, "  \ngamma\n")
		}
	})

	t.Run("no newline after cut truncates backup to cut", func(t *testing.T) {
		live, backup := run(t, "alpha\npartial", 8)
		if backup != "alpha\npa" {
			t.Fatalf("backup = %q, want %q", backup, "alpha\npa")
		}
		if live != "rtial" {
			t.Fatalf("live = %q, want %q", live, "rtial")
		}
	})
}
