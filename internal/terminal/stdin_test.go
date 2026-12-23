//go:build !windows

package terminal

import (
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/terminal/pty"
)

// Maximum time a test waits for terminal output or write completion.
const stdinPatience = time.Minute

func TestPTYReaderFinishesWhenADescendantKeepsTheSlaveOpen(t *testing.T) {
	t.Parallel()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	defer master.Close()
	r := newJobs(&Terminal{})
	j := newJob("proc_inherited", "command", "")
	code := 7
	j.Persist = true
	if j.pty, err = ptyOn(master); err != nil {
		t.Fatal(err)
	}
	j.pty.code = &code
	r.track(j, func() { r.readPty(j) })
	// Let the reader start while the direct child is still alive.
	time.Sleep(100 * time.Millisecond)
	j.pty.exited()
	select {
	case <-j.readerDone:
		if !j.Exited() || j.code == nil || *j.code != code {
			t.Fatalf("missing PTY exit status %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("reader stayed blocked on an inherited slave after exit")
	}
}

// TestPTYReaderWaitsWithoutATimerWhileTheProcessLives verifies ReadLive blocks without polling while the process is
// alive, wakes on slave output or exited(), returns immediately after exit, and lets ReadWithin drain trailing output.
func TestPTYReaderWaitsWithoutATimerWhileTheProcessLives(t *testing.T) {
	t.Parallel()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	p, err := ptyOn(master)
	if err != nil {
		master.Close()
		t.Fatal(err)
	}
	defer p.hangup()

	type readResult struct {
		data  string
		ready bool
		err   error
	}

	gotData := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 64)
		n, ready, err := p.ReadLive(buf)
		gotData <- readResult{data: string(buf[:n]), ready: ready, err: err}
	}()
	select {
	case r := <-gotData:
		t.Fatalf("ReadLive returned before slave wrote output: %+v", r)
	case <-time.After(30 * time.Millisecond):
	}
	if _, err := slave.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-gotData:
		if r.err != nil || !r.ready || r.data != "x" {
			t.Fatalf("ReadLive after slave write = %+v, want {data:\"x\" ready:true err:nil}", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLive did not return after slave wrote output")
	}

	gotExit := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 64)
		n, ready, err := p.ReadLive(buf)
		gotExit <- readResult{data: string(buf[:n]), ready: ready, err: err}
	}()
	select {
	case r := <-gotExit:
		t.Fatalf("ReadLive returned before exited(): %+v", r)
	case <-time.After(30 * time.Millisecond):
	}
	p.exited()
	select {
	case r := <-gotExit:
		if r.err != nil || r.ready || r.data != "" {
			t.Fatalf("ReadLive after exited() = %+v, want {data:\"\" ready:false err:nil}", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLive did not return after exited()")
	}

	buf := make([]byte, 64)
	if n, ready, err := p.ReadLive(buf); n != 0 || ready || err != nil {
		t.Fatalf("ReadLive after exit = (%d, %v, %v), want (0, false, nil)", n, ready, err)
	}
	if _, err := slave.Write([]byte("z")); err != nil {
		t.Fatal(err)
	}
	n, ready, err := p.ReadWithin(buf, 50*time.Millisecond)
	if err != nil || !ready || string(buf[:n]) != "z" {
		t.Fatalf("ReadWithin after exit = (%q, %v, %v), want (\"z\", true, nil)", string(buf[:n]), ready, err)
	}
}

// TestPTYCloseEndsALiveRead verifies hangup wakes a goroutine blocked in ReadLive with io.EOF.
func TestPTYCloseEndsALiveRead(t *testing.T) {
	t.Parallel()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer slave.Close()
	p, err := ptyOn(master)
	if err != nil {
		master.Close()
		t.Fatal(err)
	}

	got := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		_, _, err := p.ReadLive(buf)
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("ReadLive returned before hangup: %v", err)
	case <-time.After(30 * time.Millisecond):
	}
	p.hangup()
	select {
	case err := <-got:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("ReadLive after hangup err = %v, want io.EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ReadLive did not return after hangup")
	}
}

// catJob tracks a running cat process on a PTY and its captured output.
type catJob struct {
	j    *Job
	mu   sync.Mutex
	seen strings.Builder
	more chan struct{}
}

func catting(t *testing.T, r *Jobs, id string) *catJob {
	t.Helper()
	dir := t.TempDir()
	p, err := startPty([]string{"cat"}, dir, os.Environ(), 30, 120)
	if err != nil {
		t.Fatalf("failed to start PTY: %v", err)
	}
	t.Cleanup(func() { p.Close() })
	j := newJob(id, "cat", "")
	j.pty, j.Pid, j.Cwd = p, p.Pid(), dir
	r.mu.Lock()
	r.insertRunning(j)
	r.mu.Unlock()
	c := &catJob{j: j, more: make(chan struct{}, 1)}
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := p.Read(buf)
			if n > 0 {
				c.mu.Lock()
				c.seen.Write(buf[:n])
				c.mu.Unlock()
				select {
				case c.more <- struct{}{}:
				default:
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return c
}

// until blocks until text appears in the captured terminal output.
func (c *catJob) until(t *testing.T, text string) string {
	t.Helper()
	deadline := time.After(stdinPatience)
	for {
		c.mu.Lock()
		seen := c.seen.String()
		c.mu.Unlock()
		if strings.Contains(seen, text) {
			return seen
		}
		select {
		case <-c.more:
		case <-deadline:
			t.Fatalf("timed out waiting for %q in output %q", text, seen)
		}
	}
}

// Recorded Allow callback invocation.
type asked struct{ sent, data, cwd string }

// recording returns an Allow callback that approves writes and records each invocation.
func recording(into *[]asked) Allow {
	return func(sent, data, cwd string) bool {
		*into = append(*into, asked{sent, data, cwd})
		return true
	}
}

// Rejected write or submit calls send no bytes and are excluded from subsequent history checks.
func TestARefusedWriteSendsNothingToTheProcess(t *testing.T) {
	t.Parallel()
	r := newJobs(&Terminal{})
	c := catting(t, r, "proc_w4refuse")
	refuse := func(_, data, _ string) bool { return !strings.Contains(data, "rm -f") }

	for name, report := range map[string]*Report{
		"write":  r.Write(nil, "", c.j.ID, "rm -f one", refuse),
		"submit": r.Submit(nil, "", c.j.ID, "rm -f two", refuse),
	} {
		if report.Status != "error" || report.Error != errRefused.Error() || report.BytesWritten != nil {
			t.Fatalf("refused %s reported %+v", name, report)
		}
	}
	report := r.Submit(nil, "", c.j.ID, "after", refuse)
	if report.Status != "ok" || report.BytesWritten == nil || *report.BytesWritten != len("after"+ptyEnter) {
		t.Fatalf("expected ok submit, got %+v", report)
	}
	// PTY output preserves write order, so any rejected text would appear before the accepted submit.
	if seen := c.until(t, "after"); strings.Contains(seen, "rm -f") {
		t.Fatalf("rejected text reached process: %q", seen)
	}
	var asks []asked
	r.Write(nil, "", c.j.ID, "x", recording(&asks))
	if len(asks) != 1 || asks[0].sent != "after"+ptyEnter {
		t.Fatalf("subsequent check received %+v, want only accepted text", asks)
	}
}

// A write that leaves a pending line longer than typedKept sends nothing, says why, and adds nothing to the input history.
func TestALineOverTheLimitIsNotSent(t *testing.T) {
	t.Parallel()
	r := newJobs(&Terminal{})
	c := catting(t, r, "proc_w4over")
	report := r.Write(nil, "", c.j.ID, strings.Repeat("y", typedKept+1), nil)
	want := "The input was not sent because the line exceeds the " + strconv.Itoa(typedKept) + "-byte limit. Send Enter before the line " +
		"reaches that length."
	if report.Status != "error" || report.Error != want || report.BytesWritten != nil {
		t.Fatalf("long write reported %+v", report)
	}
	var asks []asked
	r.Submit(nil, "", c.j.ID, "after", recording(&asks))
	if len(asks) != 1 || asks[0].sent != "" {
		t.Fatalf("check after the refused line received %+v, want one check with empty earlier input", asks)
	}
	if seen := c.until(t, "after"); strings.Contains(seen, "yyyy") {
		t.Fatalf("refused line reached process: %q", seen)
	}
}

// Allow checks receive prior input, the new payload, and the initial working directory; unchecked writes still update history.
func TestTheCheckReadsWhatWasSentBeforeNewestLast(t *testing.T) {
	t.Parallel()
	r := newJobs(&Terminal{})
	c := catting(t, r, "proc_w4order")
	var asks []asked
	r.Write(nil, "", c.j.ID, "cd sub", recording(&asks))
	r.Write(nil, "", c.j.ID, ptyEnter, nil)
	r.Submit(nil, "", c.j.ID, "ls", recording(&asks))
	r.Write(nil, "", c.j.ID, "\x15", recording(&asks))
	want := []asked{
		{"", "cd sub", c.j.Cwd},
		{"cd sub" + ptyEnter, "ls" + ptyEnter, c.j.Cwd},
		{"cd sub" + ptyEnter + "ls" + ptyEnter, "\x15", c.j.Cwd},
	}
	if len(asks) != len(want) {
		t.Fatalf("got %d checks (%+v), want %d (%+v)", len(asks), asks, len(want), want)
	}
	for i := range want {
		if asks[i] != want[i] {
			t.Errorf("check %d = %+v, want %+v", i, asks[i], want[i])
		}
	}
}

// Separate processes maintain independent input histories.
func TestTwoProcessesKeepTheirOwnHistory(t *testing.T) {
	t.Parallel()
	r := newJobs(&Terminal{})
	a, b := catting(t, r, "proc_w4first"), catting(t, r, "proc_w4second")
	var asks []asked
	r.Submit(nil, "", a.j.ID, "cd /", recording(&asks))
	r.Write(nil, "", b.j.ID, "rm -f ", recording(&asks))
	r.Write(nil, "", a.j.ID, "rm -f ", recording(&asks))
	r.Write(nil, "", b.j.ID, "x", recording(&asks))
	want := []string{"", "", "cd /" + ptyEnter, "rm -f "}
	for i, sent := range want {
		if i >= len(asks) || asks[i].sent != sent {
			t.Fatalf("got checks %+v, want histories %q", asks, want)
		}
	}
	if asks[1].cwd != b.j.Cwd || asks[2].cwd != a.j.Cwd {
		t.Fatalf("check received wrong process cwd: %+v", asks)
	}
}

// Check and write are serialized per process so concurrent writes cannot interleave.
func TestTheCheckAndTheWriteOfOneProcessAreHeldTogether(t *testing.T) {
	t.Parallel()
	r := newJobs(&Terminal{})
	c := catting(t, r, "proc_w4held")
	entered, release := make(chan struct{}), make(chan struct{})
	reports, second := make(chan *Report, 2), make(chan string, 1)
	go func() {
		reports <- r.Write(nil, "", c.j.ID, "first", func(string, string, string) bool {
			close(entered)
			<-release
			return true
		})
	}()
	select {
	case <-entered:
	case <-time.After(stdinPatience):
		t.Fatal("first write never reached Allow check")
	}
	if c.j.typing.TryLock() {
		c.j.typing.Unlock()
		close(release)
		t.Fatal("concurrent write acquired typing lock before first write finished")
	}
	go func() {
		reports <- r.Write(nil, "", c.j.ID, "second", func(sent, _, _ string) bool {
			second <- sent
			return true
		})
	}()
	close(release)
	for range 2 {
		select {
		case report := <-reports:
			if report.Status != "ok" {
				t.Fatalf("write failed: %+v", report)
			}
		case <-time.After(stdinPatience):
			t.Fatal("timed out waiting for write")
		}
	}
	if sent := <-second; sent != "first" {
		t.Fatalf("second check received prior input %q, want %q", sent, "first")
	}
}

// Allow checks always receive the full current input line from its start, even across large writes; failed writes do not update history.
func TestTheCheckIsGivenTheLineInProgressFromItsStart(t *testing.T) {
	t.Parallel()
	r := newJobs(&Terminal{})
	c := catting(t, r, "proc_w4long")
	var asks []asked
	history := ""
	send := func(data string) {
		if report := r.Write(nil, "", c.j.ID, data, recording(&asks)); report.Status == "ok" {
			history += data
		}
	}
	send("rm -f")
	for range 9 {
		send(strings.Repeat(" ", 8192))
	}
	before := history
	send("/x" + ptyEnter)
	last := asks[len(asks)-1]
	if last.data != "/x"+ptyEnter {
		t.Fatalf("last check received data %q", last.data)
	}
	start := len(before) - len(last.sent)
	if !strings.HasSuffix(before, last.sent) || start > 0 && !strings.ContainsAny(before[start-1:start], "\r\n") {
		t.Fatalf("check received %d of %d bytes, starting mid-line in %q", len(last.sent), len(before),
			strings.TrimRight(before[:min(len(before), 16)], " "))
	}
}
