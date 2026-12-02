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

	"github.com/nickheyer/icebath/v2/internal/monitoring"
	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Longest one read waits inside the extension for the command to write something, and what the call may take beyond it
	readWait  = 10 * time.Second
	readSlack = 20 * time.Second
	// Shortest and longest pause after a read that came back at once with nothing, as an extension that runs as a module answers
	quietPause = 20 * time.Millisecond
	quietMost  = 250 * time.Millisecond
	// How long a command asked to stop has to say it ended before it is given up on
	killGrace = 10 * time.Second
)

// Codes of a command that was given up on: its extension stopped answering, the environment went, it never said it ended once stopped
const (
	lostCode     = 255
	goneCode     = 130
	givenUpCode  = 137
	readingLimit = readWait + readSlack
)

// Ids handed the commands of the places of extensions, which have none of their own on this computer
var pids atomic.Int64

// A command of a place of an extension as the shell waits on it: what the extension reads of it poured into a pipe as it comes, so no
// more of its output is held than one read brings, and its code once it ended
type process struct {
	runner *runner
	id     string
	pid    int
	out    *os.File
	done   chan struct{}
	code   int

	mu sync.Mutex
	// When it was asked to stop, after which an extension that never says it ended is given up on
	stopped time.Time
}

// Follows the process the extension started, reading what it writes from now on
func (r *runner) follow(id string) (*process, error) {
	if id == "" {
		return nil, fmt.Errorf("The extension %s started no command.", r.site.from)
	}
	read, write, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	p := &process{runner: r, id: id, pid: int(pids.Add(1)), out: read, done: make(chan struct{})}
	go p.pump(write)
	return p, nil
}

// Reads what the process writes until it ended, pouring it into the pipe the shell reads: a read waits inside the extension for something
// to come, and one that came back at once with nothing is followed by a pause that grows. An extension that stops answering ends the
// command with a line that says so, and the place's environment going ends it as interrupted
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
		// A shell that stopped reading, as it gave the command up, leaves what comes after unread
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

// What the command's output says once its extension stopped answering, the loss told to what measures the places
func (p *process) loss(err error) string {
	r := p.runner
	if told := r.places.told; told != nil {
		told.Tell(monitoring.Event{Name: lost, Cause: monitoring.Classify(err.Error()), Labels: map[string]string{"profile": r.cfg.Profile(),
			"extension": r.site.extension}})
	}
	return fmt.Sprintf("The extension %s that runs this place stopped answering, so what became of the command is not known: %s",
		r.site.from, strs.Full(err.Error()))
}

// Whether the process was asked to stop long enough ago that the extension's silence about its end is taken as its end
func (p *process) givenUp() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.stopped.IsZero() && time.Since(p.stopped) > killGrace
}

// Asks the extension to stop the process and what it started, at once with no grace when force is set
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
		r.places.log(r.cfg.Profile(), r.site.from, err, "The extension of a place did not stop a command")
	}
}

func (p *process) Output() *os.File { return p.out }
func (p *process) Pid() int         { return p.pid }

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

// Says each line the process writes as it comes, answering the last one that held something and its code once it ended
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
	// What a line too long to say left unread is read to its end, so the process is never held up writing it
	io.Copy(io.Discard, p.out)
	code, _ := p.Wait(0)
	return last, code
}
