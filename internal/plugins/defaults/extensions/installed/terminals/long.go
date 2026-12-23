package terminals

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Timeouts for starting, writing to, attaching to, and stopping a long-lived extension process.
const (
	longStart = time.Minute
	longWrite = 30 * time.Second
	longQuick = 15 * time.Second
)

// ProcessesOutlive reports whether the extension declared that background processes outlive cleanup and stay reachable through the same
// environment, so their results are still collected after teardown.
func (e *environment) ProcessesOutlive() bool {
	return e.runner.spec.GetProcessesOutlive()
}

// sandbox returns the active environment handle, or an error when the backend has no long-lived processes or no environment.
func (r *runner) sandbox() (string, error) {
	if !r.spec.GetProcesses() {
		return "", fmt.Errorf("Extension %s does not run long-lived processes.", r.site.from)
	}
	made := r.current()
	if made == nil {
		return "", fmt.Errorf("Extension %s has no command environment running.", r.site.from)
	}
	return made.GetEnvironment(), nil
}

// StartProcess starts argv as the long-lived process name inside the extension's environment with vars exported.
func (e *environment) StartProcess(ctx context.Context, name string, argv []string, vars map[string]string) (*terminal.ProcessStream, error) {
	r := e.runner
	sandbox, err := r.sandbox()
	if err != nil {
		return nil, err
	}
	var started protocolv1.TerminalProcess
	if err := r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalStart{Environment: sandbox, Name: name, Argv: argv, Vars: vars}, &started,
		longStart); err != nil {
		return nil, fmt.Errorf("Extension %s failed to start process %s: %s", r.site.from, name, strs.Full(err.Error()))
	}
	if started.GetProcess() == "" {
		return nil, &terminal.ProcessRunningError{Name: name}
	}
	return r.stream(terminal.ProcessRef{Sandbox: sandbox, Name: name}, started.GetProcess()), nil
}

// AttachProcess returns the running long-lived process name started earlier, or nil.
func (e *environment) AttachProcess(ctx context.Context, name string) *terminal.ProcessStream {
	r := e.runner
	sandbox, err := r.sandbox()
	if err != nil {
		return nil
	}
	var found protocolv1.TerminalProcess
	if r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalAttach{Environment: sandbox, Name: name}, &found, longQuick) != nil ||
		found.GetProcess() == "" {
		return nil
	}
	return r.stream(terminal.ProcessRef{Sandbox: sandbox, Name: name}, found.GetProcess())
}

// StopProcess stops the long-lived process name and its process tree, reporting whether it was running.
func (e *environment) StopProcess(ctx context.Context, name string) bool {
	r := e.runner
	sandbox, err := r.sandbox()
	if err != nil {
		return false
	}
	var stopped protocolv1.TerminalStopped
	if err := r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalStop{Environment: sandbox, Name: name}, &stopped, longQuick); err != nil {
		r.places.log(r.cfg.Profile(), r.site.from, err, "Extension failed to stop a long-lived process")
		return false
	}
	return stopped.GetRunning()
}

// stream wraps the extension process id as a terminal process stream: standard input goes out through TerminalWrite, and standard output
// arrives through TerminalRead until the process exits.
func (r *runner) stream(ref terminal.ProcessRef, id string) *terminal.ProcessStream {
	read, write := io.Pipe()
	done := make(chan struct{})
	var code int
	go func() {
		defer close(done)
		for {
			var output protocolv1.TerminalOutput
			err := r.places.call(r.ctx, r.cfg, r.site, &protocolv1.TerminalRead{Process: id, Wait: durationpb.New(readWait)}, &output,
				readingLimit)
			switch {
			case err != nil && r.ctx.Err() != nil:
				code = goneCode
				write.CloseWithError(r.ctx.Err())
				return
			case err != nil:
				code = lostCode
				write.CloseWithError(err)
				return
			}
			// A write fails once the reader closed standard output; draining goes on until the process exits, so its code is known.
			if data := output.GetData(); len(data) > 0 {
				write.Write(data)
			}
			if output.GetExited() {
				code = int(output.GetCode())
				write.Close()
				return
			}
		}
	}()
	stdin := &longInput{runner: r, id: id}
	return terminal.NewProcessStream(ref, stdin, read, done, func() int { return code })
}

// longInput writes to a long-lived extension process's standard input.
type longInput struct {
	runner *runner
	id     string
	mu     sync.Mutex
	closed bool
}

func (w *longInput) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	r := w.runner
	ctx, cancel := context.WithTimeout(r.ctx, longWrite)
	defer cancel()
	if err := r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalWrite{Process: w.id, Data: data}, nil, longWrite); err != nil {
		return 0, errors.Join(io.ErrClosedPipe, err)
	}
	return len(data), nil
}

func (w *longInput) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	r := w.runner
	ctx, cancel := context.WithTimeout(r.ctx, longWrite)
	defer cancel()
	return r.places.call(ctx, r.cfg, r.site, &protocolv1.TerminalWrite{Process: w.id, Close: true}, nil, longWrite)
}
