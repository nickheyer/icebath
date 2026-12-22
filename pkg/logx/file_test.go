package logx

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

const testLinePad = "xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"

// formatLine formats a fixed-width numbered log line for rotation tests: 73 bytes with its line end.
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

// keepOpen opens path the way a process that keeps its log open does: one descriptor every write appends through.
func keepOpen(t *testing.T, path string) *os.File {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// put writes text through f in one write.
func put(t *testing.T, f *os.File, text string) {
	t.Helper()
	if _, err := f.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
}

// read returns the contents of path.
func read(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// noTemporary fails t when a rotation left a temporary file in dir.
func noTemporary(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") {
			t.Fatalf("leftover temp file behind: %s", entry.Name())
		}
	}
}

// trimWithoutCollapse takes the steps Trim takes for a log a process keeps open on a system that cannot collapse a range of a file, so
// those steps run on every system.
func trimWithoutCollapse(path string, size int64, keep int) error {
	if info, err := os.Stat(path); err != nil || info.Size() <= size {
		return nil
	}
	r, err := take(path, keep)
	if err != nil || r == nil {
		return err
	}
	defer r.close()
	if err := r.publish(); err != nil {
		r.back()
		return err
	}
	cut, err := r.rest()
	if cut {
		r.done()
	} else {
		r.back()
	}
	return err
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
	cut := collapse(f, probeSize-1)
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
	dir := t.TempDir()
	path := filepath.Join(dir, "held-nocollapse.log")
	writer, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	// The trim moves the whole first batch into .1, each line exactly once.
	const firstBatch = 60
	for i := range firstBatch {
		if _, err := writer.Write([]byte(formatLine(i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := trimWithoutCollapse(path, 512, 10); err != nil {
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

	// The writer goes on through the same descriptor while the log is trimmed over and over. No line may be split or duplicated.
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
		if err := trimWithoutCollapse(path, 512, 100); err != nil {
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

// TestInPlaceRotationWaitsForALineBeingWritten rotates a log in the state a rotation sees while the kernel copies one write across a
// page boundary: 56 lines of 73 bytes end at byte 4088, and a reader finds only "line 000", the first 8 bytes of the next line, below
// byte 4096. The rotation must not cut that line. When it cannot empty the log, the log and the earlier backups must stay unchanged.
func TestInPlaceRotationWaitsForALineBeingWritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held.log")
	writer := keepOpen(t, path)
	earlier := map[int]string{}
	for i := 1; i <= 3; i++ {
		earlier[i] = formatLine(900 + i)
		if err := os.WriteFile(numbered(path, i), []byte(earlier[i]), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 56 {
		put(t, writer, formatLine(i))
	}
	put(t, writer, formatLine(56)[:8])
	before := read(t, path)
	if len(before) != 4096 || !strings.HasSuffix(before, "\nline 000") {
		t.Fatalf("log before the rotation = %d bytes ending %q, want 4096 ending in the first 8 bytes of a line", len(before),
			before[max(len(before)-16, 0):])
	}

	if err := trimWithoutCollapse(path, 512, 3); err != nil {
		t.Fatalf("rotating a log with a line being written failed: %v", err)
	}
	if after := read(t, path); after != before {
		t.Fatalf("the rotation changed a log whose last line had not ended: %d bytes, want the %d it had", len(after), len(before))
	}
	for i, text := range earlier {
		if got := read(t, numbered(path, i)); got != text {
			t.Fatalf("backup .%d = %q after a rotation that did not happen, want %q", i, got, text)
		}
	}
	noTemporary(t, dir)

	// The writer ends the line and writes one more, and the next rotation empties the log.
	put(t, writer, formatLine(56)[8:])
	put(t, writer, formatLine(57))
	if err := trimWithoutCollapse(path, 512, 3); err != nil {
		t.Fatalf("rotation after the line ended failed: %v", err)
	}
	moved := collectNumbers(t, numbered(path, 1), 0)
	if len(moved) != 58 {
		t.Fatalf(".1 has %d lines, want 58", len(moved))
	}
	for i := range 58 {
		if moved[i] != 1 {
			t.Fatalf("number %d in .1 count = %d, want 1", i, moved[i])
		}
	}
	if live := read(t, path); live != "" {
		t.Fatalf("live log after the rotation = %q, want empty", live)
	}
	for i := 2; i <= 3; i++ {
		if got := read(t, numbered(path, i)); got != earlier[i-1] {
			t.Fatalf("backup .%d = %q, want the earlier .%d %q", i, got, i-1, earlier[i-1])
		}
	}
	if _, err := os.Lstat(numbered(path, 4)); !os.IsNotExist(err) {
		t.Fatalf("backup beyond keep exists, stat err = %v", err)
	}
	noTemporary(t, dir)
}

// TestInPlaceRotationTakesALineFinishedMeanwhile copies a log while its writer is in the middle of a line, and the writer ends the line
// before the rotation empties the log. The backup takes that line whole once it ended, never the part that was there at the copy.
func TestInPlaceRotationTakesALineFinishedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held.log")
	writer := keepOpen(t, path)
	for i := range 56 {
		put(t, writer, formatLine(i))
	}
	put(t, writer, formatLine(56)[:8])

	r, err := take(path, 3)
	if err != nil || r == nil {
		t.Fatalf("take = %v, %v, want a rotation", r, err)
	}
	defer r.close()
	if copied := collectNumbers(t, r.tmp, 0); len(copied) != 56 {
		t.Fatalf("backup copied %d lines, want the 56 that had ended", len(copied))
	}
	if err := r.publish(); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	put(t, writer, formatLine(56)[8:])
	put(t, writer, formatLine(57))
	cut, err := r.rest()
	if err != nil || !cut {
		t.Fatalf("rest = %t, %v, want the log emptied", cut, err)
	}
	r.done()

	moved := collectNumbers(t, numbered(path, 1), 0)
	if len(moved) != 58 {
		t.Fatalf(".1 has %d lines, want 58", len(moved))
	}
	for i := range 58 {
		if moved[i] != 1 {
			t.Fatalf("number %d in .1 count = %d, want 1", i, moved[i])
		}
	}
	if live := read(t, path); live != "" {
		t.Fatalf("live log after the rotation = %q, want empty", live)
	}
}

// TestCollapseKeepsALineBeingWrittenWhole collapses the start of a log while its writer is in the middle of a line, then lets the
// writer end it. The line stays in the log whole, after the blank line that covers the bytes already in the backup.
func TestCollapseKeepsALineBeingWrittenWhole(t *testing.T) {
	dir := t.TempDir()
	block, ok := probeCollapse(t, dir)
	if !ok {
		t.Skip("filesystem does not support range collapse")
	}
	path := filepath.Join(dir, "held.log")
	writer := keepOpen(t, path)
	lines := int(2*block)/len(formatLine(0)) + 1
	for i := range lines {
		put(t, writer, formatLine(i))
	}
	put(t, writer, formatLine(lines)[:8])

	r, err := take(path, 3)
	if err != nil || r == nil {
		t.Fatalf("take = %v, %v, want a rotation", r, err)
	}
	defer r.close()
	if err := r.publish(); err != nil {
		t.Fatalf("publish failed: %v", err)
	}
	cut, err := r.blocks()
	if err != nil || !cut {
		t.Fatalf("blocks = %t, %v, want the start of the log collapsed", cut, err)
	}
	r.done()
	put(t, writer, formatLine(lines)[8:])
	put(t, writer, formatLine(lines+1))

	if moved := collectNumbers(t, numbered(path, 1), 0); len(moved) != lines {
		t.Fatalf(".1 has %d lines, want %d", len(moved), lines)
	}
	counts := collectNumbers(t, path, 3)
	if len(counts) != lines+2 {
		t.Fatalf("collected %d unique numbers, want %d", len(counts), lines+2)
	}
	for i := range lines + 2 {
		if counts[i] != 1 {
			t.Fatalf("number %d appeared %d times, want 1", i, counts[i])
		}
	}
}

// TestTrimNeverCutsALineBeingWritten trims a held log through Trim while its writer is in the middle of a line, then lets the writer
// end the line and trims again. It runs on every file system, with or without collapse.
func TestTrimNeverCutsALineBeingWritten(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "held.log")
	writer := keepOpen(t, path)
	const total = 200
	const keep = 10
	for i := range total {
		put(t, writer, formatLine(i))
	}
	put(t, writer, formatLine(total)[:8])
	if err := Trim(path, 1024, keep, true); err != nil {
		t.Fatalf("Trim failed: %v", err)
	}
	for _, name := range Older(path, keep) {
		collectNumbers(t, name, 0)
	}
	put(t, writer, formatLine(total)[8:])
	if err := Trim(path, 1024, keep, true); err != nil {
		t.Fatalf("Trim after the line ended failed: %v", err)
	}
	counts := collectNumbers(t, path, keep)
	if len(counts) != total+1 {
		t.Fatalf("collected %d unique numbers, want %d", len(counts), total+1)
	}
	for i := range total + 1 {
		if counts[i] != 1 {
			t.Fatalf("number %d appeared %d times, want 1", i, counts[i])
		}
	}
	noTemporary(t, dir)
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
	// The loop may not have looked while the log was past its limit, when the writer ran through every line between two looks: this
	// look rotates it then.
	if err := Trim(path, 512, keep, false); err != nil {
		t.Fatalf("final Trim failed: %v", err)
	}
	// One final line after trimming makes the writer open a fresh live file.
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

		if err := copyOut(path, 1); err == nil {
			t.Fatal("expected copyOut to fail when target is a non-empty directory")
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != original {
			t.Fatalf("log modified after failed copyOut: got %q, want %q", got, original)
		}
		noTemporary(t, dir)
	})

	t.Run("read-only log folder", func(t *testing.T) {
		if runtime.GOOS == "windows" || os.Geteuid() == 0 {
			t.Skip("read-only directory permission test requires non-root Unix")
		}
		roDir := t.TempDir()
		path := filepath.Join(roDir, "app.log")
		original := "keep me\n"
		if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(roDir, 0o700) })

		if err := copyOut(path, 1); err == nil {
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
		if len(entries) != 1 {
			t.Fatalf("expected only the log in the read-only dir, found %d files", len(entries))
		}
	})
}

// TestBlankCoversWhatTheRotationMoved removes the first cut bytes of a log the way a collapse does and checks what blank leaves: one
// blank line in place of the bytes already in the backup, then the line still being written, whole.
func TestBlankCoversWhatTheRotationMoved(t *testing.T) {
	const text = "alpha\nbeta\ngamma\ndel"
	// Just past "gamma\n": "del" is a line still being written.
	const moved = 17
	for _, c := range []struct {
		name string
		cut  int
		live string
	}{
		{"cut at a line end", 11, "     \ndel"},
		{"cut inside a line", 8, "        \ndel"},
		{"cut where the moved bytes end", moved, "del"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "live.log")
			if err := os.WriteFile(path, []byte(text[c.cut:]), 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(path, os.O_RDWR, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := blank(f, int64(moved-c.cut)); err != nil {
				t.Fatalf("blank failed: %v", err)
			}
			live := read(t, path)
			if live != c.live {
				t.Fatalf("live = %q, want %q", live, c.live)
			}
			// The backup holds text up to moved: both files together hold every line of text once, whole.
			var lines []string
			for _, line := range strings.Split(text[:moved]+live, "\n") {
				if strings.TrimSpace(line) != "" {
					lines = append(lines, line)
				}
			}
			if want := []string{"alpha", "beta", "gamma", "del"}; !slices.Equal(lines, want) {
				t.Fatalf("lines of the backup and the log = %q, want %q", lines, want)
			}
		})
	}
}

func TestEndsFindsWholeLines(t *testing.T) {
	long := strings.Repeat("x", lineMost+10)
	// The first two bytes of the euro sign, the rest of which the writer has not written yet.
	unfinished := strings.Repeat("x", lineMost) + "\xe2\x82"
	for _, c := range []struct {
		name  string
		text  string
		from  int64
		end   int64
		added bool
	}{
		{"lines then a line being written", "a\nbb\nccc", 0, 5, false},
		{"no line end yet", "partial", 0, 0, false},
		{"nothing ended past from", "a\nbb\nccc", 5, 5, false},
		{"a run too long for one line", long, 0, int64(len(long)), true},
		{"a run too long ending inside a character", unfinished, 0, lineMost, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "live.log")
			if err := os.WriteFile(path, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			end, added, err := ends(f, c.from, int64(len(c.text)))
			if err != nil || end != c.end || added != c.added {
				t.Fatalf("ends = %d, %t, %v, want %d, %t", end, added, err, c.end, c.added)
			}
		})
	}
}

// TestTrimWithoutBackupsStartsAFreshLog rotates a log with keep at 0 after its writer left the last line unfinished: the next write
// starts a fresh file instead of continuing that line.
func TestTrimWithoutBackupsStartsAFreshLog(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	var text strings.Builder
	for i := range 10 {
		text.WriteString(formatLine(i))
	}
	text.WriteString(formatLine(10)[:9])
	if err := os.WriteFile(path, []byte(text.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Trim(path, 512, 0, false); err != nil {
		t.Fatalf("Trim failed: %v", err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatalf("log still exists after a rotation with keep at 0, stat err = %v", err)
	}
	if older := Older(path, 3); len(older) != 0 {
		t.Fatalf("backups %q after a rotation with keep at 0, want an empty list", older)
	}
	noTemporary(t, dir)

	logFile := NewFile(path, 0, 0).Within(dir)
	if _, err := logFile.Write([]byte(formatLine(11))); err != nil {
		t.Fatal(err)
	}
	logFile.Close()
	if counts := collectNumbers(t, path, 0); len(counts) != 1 || counts[11] != 1 {
		t.Fatalf("fresh log numbers = %v, want only 11", counts)
	}
}

func TestRotationDropsLeftoversAndBackupsBeyondKeep(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	var live strings.Builder
	for i := range 20 {
		live.WriteString(formatLine(i))
	}
	files := map[string]string{path: live.String()}
	for i := 1; i <= 5; i++ {
		files[numbered(path, i)] = formatLine(900 + i)
	}
	// A leftover from an interrupted rotation of app.log, and a temporary file that belongs to app.log.x.
	leftover := filepath.Join(dir, ".app.log.12345.tmp")
	other := filepath.Join(dir, ".app.log.x.12345.tmp")
	files[leftover], files[other] = "stale", "another log"
	for name, text := range files {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := Trim(path, 512, 3, false); err != nil {
		t.Fatalf("Trim failed: %v", err)
	}
	for name, text := range map[string]string{numbered(path, 1): live.String(), numbered(path, 2): formatLine(901),
		numbered(path, 3): formatLine(902)} {
		if got := read(t, name); got != text {
			t.Errorf("%s = %q, want %q", filepath.Base(name), got, text)
		}
	}
	for _, gone := range []string{numbered(path, 4), numbered(path, 5), leftover} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s still exists after the rotation, stat err = %v", filepath.Base(gone), err)
		}
	}
	if got := read(t, other); got != "another log" {
		t.Errorf("temporary file for app.log.x = %q, want it untouched", got)
	}
}
