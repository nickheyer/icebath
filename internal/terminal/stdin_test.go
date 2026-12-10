//go:build !windows

package terminal

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Maximum time a test waits for terminal output or write completion.
const stdinPatience = time.Minute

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
