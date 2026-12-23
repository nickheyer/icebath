package terminals

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/monitoring"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

const (
	// Timeout for a single extension read call and extra RPC overhead margin.
	readWait  = 10 * time.Second
	readSlack = 20 * time.Second
	// Exponential backoff bounds after an empty non-blocking read (used by WebAssembly extensions).
	quietPause = 20 * time.Millisecond
	quietMost  = 250 * time.Millisecond
	// Grace period after a kill request before treating an unresponsive extension as terminated.
	killGrace = 10 * time.Second
)

// Exit codes synthesized when a command terminates abnormally.
const (
	lostCode     = 255
	goneCode     = 130
	givenUpCode  = 137
	readingLimit = readWait + readSlack
)

// pids generates synthetic local PIDs for extension-managed processes.
var pids atomic.Int64

// process streams output from a command running in an extension terminal into an OS pipe.
type process struct {
	runner *runner
	id     string
	pid    int
	out    *os.File
	done   chan struct{}
	code   int

	mu sync.Mutex
	// stopped records when termination was requested, after which unresponsive extensions are timed out.
	stopped time.Time
}

// follow attaches to a started extension process and begins streaming its output.
func (r *runner) follow(id string) (*process, error) {
	if id == "" {
		return nil, fmt.Errorf("Extension %s failed to start a command process.", r.site.from)
	}
	read, write, err := terminal.OutputPipe()
	if err != nil {
		return nil, err
	}
	p := &process{runner: r, id: id, pid: int(pids.Add(1)), out: read, done: make(chan struct{})}
	go p.pump(write)
	return p, nil
}

// pump polls the extension for process output until exit, kill timeout, or error.
func (p *process) pump(w *os.File) {
	defer close(p.done)
	defer w.Close()
	r, pause := p.runner, quietPause
	for {
		began := time.Now()
		var output protocolv1.TerminalOutput
		err := r.places.call(r.ctx, r.cfg, r.site, &protocolv1.TerminalRead{Process: p.id, Wait: durationpb.New(readWait)}, &output,
			readingLimit)
		switch {
		case err != nil && r.ctx.Err() != nil:
			p.code = goneCode
			return
		case err != nil:
			p.code = lostCode
			w.WriteString("\n[" + p.loss(err) + "]\n")
			return
		}
		// Writes are ignored if the shell closes the read pipe early.
		if data := output.GetData(); len(data) > 0 {
			w.Write(data)
		}
		if output.GetExited() {
			p.code = int(output.GetCode())
			return
		}
		if p.givenUp() {
			p.code = givenUpCode
			return
		}
		if len(output.GetData()) > 0 || time.Since(began) >= quietPause {
			pause = quietPause
			continue
		}
		select {
		case <-r.ctx.Done():
		case <-time.After(pause):
		}
		pause = min(pause*2, quietMost)
	}
}

// loss records a monitoring event and returns an error message when an extension stops responding.
func (p *process) loss(err error) string {
	r := p.runner
	if told := r.places.told; told != nil {
		told.Tell(monitoring.Event{Name: lost, Cause: monitoring.Classify(err.Error()), Labels: map[string]string{"profile": r.cfg.Profile(),
			"extension": r.site.extension}})
	}
	return fmt.Sprintf("Extension %s stopped responding, so command status is unknown: %s",
		r.site.from, strs.Full(err.Error()))
}

// givenUp reports whether the kill grace period has expired.
func (p *process) givenUp() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.stopped.IsZero() && time.Since(p.stopped) > killGrace
}

// stop requests process termination in the extension, sending a forceful signal when force is true.
func (p *process) stop(force bool) {
	p.mu.Lock()
	if p.stopped.IsZero() {
		p.stopped = time.Now()
	}
	p.mu.Unlock()
	r := p.runner
	ctx, cancel := context.WithTimeout(context.Background(), quick)
	defer cancel()
	if err := r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalKill{Process: p.id, Force: force}, nil, quick); err != nil && !unknown(err) {
		r.places.log(r.cfg.Profile(), r.site.from, err, "Extension failed to stop terminal command")
	}
}

func (p *process) Output() *os.File { return p.out }
func (p *process) Pid() int         { return p.pid }

// Done returns a channel that closes when the command has ended and its output is all in the pipe.
func (p *process) Done() <-chan struct{} { return p.done }

func (p *process) Poll() (int, bool) {
	select {
	case <-p.done:
		return p.code, true
	default:
		return 0, false
	}
}

func (p *process) Kill() error {
	p.stop(false)
	return nil
}

func (p *process) Wait(timeout time.Duration) (int, error) {
	if timeout <= 0 {
		<-p.done
		return p.code, nil
	}
	select {
	case <-p.done:
		return p.code, nil
	case <-time.After(timeout):
		return 0, context.DeadlineExceeded
	}
}

// lines streams non-empty output lines to say and returns the last non-empty line and exit code.
func (p *process) lines(say func(line string)) (string, int) {
	defer p.out.Close()
	scanner := bufio.NewScanner(p.out)
	scanner.Buffer(make([]byte, 0, 64<<10), 1<<20)
	last := ""
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if strings.TrimSpace(line) == "" {
			continue
		}
		last = line
		say(line)
	}
	if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		say(strs.Full(err.Error()))
	}
	// Drain any remaining pipe output so the process cannot block on write.
	io.Copy(io.Discard, p.out)
	code, _ := p.Wait(0)
	return last, code
}
