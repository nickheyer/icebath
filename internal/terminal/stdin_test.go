//go:build !windows

package terminal

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// Longest a test waits on a terminal's output or a write's end, which only a broken machine reaches
const stdinPatience = time.Minute

// A job of this machine on a pseudo terminal that runs cat, listed as running, and what its terminal printed so far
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
		t.Fatalf("no pseudo terminal could be started: %v", err)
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

// What the terminal printed once it printed the text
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
			t.Fatalf("the terminal never printed %q, only %q", text, seen)
		}
	}
}

// One ask of an Allow
type asked struct{ sent, data, cwd string }

// An Allow that lets everything go and keeps what it was asked
func recording(into *[]asked) Allow {
	return func(sent, data, cwd string) bool {
		*into = append(*into, asked{sent, data, cwd})
		return true
	}
}

// A refused write or submit sends not one byte to the process and does not join what the next check reads, while text let through is
// written and counted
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
			t.Fatalf("the refused %s reports %+v", name, report)
		}
	}
	report := r.Submit(nil, "", c.j.ID, "after", refuse)
	if report.Status != "ok" || report.BytesWritten == nil || *report.BytesWritten != len("after"+ptyEnter) {
		t.Fatalf("the harmless submit reports %+v", report)
	}
	// The terminal prints what reaches it in the order it arrived, so a refused text written first would show before the harmless one
	if seen := c.until(t, "after"); strings.Contains(seen, "rm -f") {
		t.Fatalf("a refused text reached the process: %q", seen)
	}
	var asks []asked
	r.Write(nil, "", c.j.ID, "x", recording(&asks))
	if len(asks) != 1 || asks[0].sent != "after"+ptyEnter {
		t.Fatalf("the next check reads %+v, want only the text that was sent", asks)
	}
}

// The check is given everything sent to the process before, newest last, the text, and the folder the process started in; a write
// nobody checks still joins what the next check reads; a submit ends its text with the terminal's Enter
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
		t.Fatalf("the checks were asked %+v, want %+v", asks, want)
	}
	for i := range want {
		if asks[i] != want[i] {
			t.Errorf("check %d was asked %+v, want %+v", i, asks[i], want[i])
		}
	}
}

// What was sent to one process is never read as sent to another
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
			t.Fatalf("the checks were asked %+v, want the histories %q", asks, want)
		}
	}
	if asks[1].cwd != b.j.Cwd || asks[2].cwd != a.j.Cwd {
		t.Fatalf("a check was given another process's folder: %+v", asks)
	}
}

// From its check to its write a text holds the process, so no other text sent to it lands between them and the next check reads the
// text the first one wrote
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
		t.Fatal("the first write never reached its check")
	}
	if c.j.typing.TryLock() {
		c.j.typing.Unlock()
		close(release)
		t.Fatal("another write to the process could run while the first was between its check and its write")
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
				t.Fatalf("a write reports %+v", report)
			}
		case <-time.After(stdinPatience):
			t.Fatal("a write never ended")
		}
	}
	if sent := <-second; sent != "first" {
		t.Fatalf("the second check read %q as sent before, want %q", sent, "first")
	}
}

// The check is given the line in progress from its start, however long it grew: a check handed the tail of a long line reads a word in
// the middle of it as the command, so "rm -f", a run of spaces past the kept length and a path is read as the path run alone. A write
// the process refuses for the length of its line is no write and the history keeps only what was sent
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
		t.Fatalf("the last check was asked of %q", last.data)
	}
	start := len(before) - len(last.sent)
	if !strings.HasSuffix(before, last.sent) || start > 0 && !strings.ContainsAny(before[start-1:start], "\r\n") {
		t.Fatalf("the check was given %d bytes of the %d sent, which start inside the line %q", len(last.sent), len(before),
			strings.TrimRight(before[:min(len(before), 16)], " "))
	}
}
