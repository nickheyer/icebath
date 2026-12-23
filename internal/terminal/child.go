package terminal

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// ChildPipe describes the request/reply descriptors passed to a child process (Windows handles when Handles is true).
type ChildPipe struct {
	Replies  uintptr
	Requests uintptr
	Handles  bool
}

// ChildRun configures a local child process communicating with its caller over a request/reply pipe pair.
type ChildRun struct {
	Program string
	Args    func(pipe ChildPipe) []string
	Stdin   string
	Env     map[string]string
	Dir     string
	Timeout time.Duration
	// Purpose recorded in the process ledger.
	Purpose string
	Serve   func(ctx context.Context, requests io.Reader, replies io.Writer)
}

// ChildResult stores the exit code, normalized output, and timeout status of a child run.
type ChildResult struct {
	Code     int
	Stdout   string
	Stderr   string
	TimedOut bool
}

// Maximum time to wait for external processes holding an output pipe after killing the child.
const childDrain = 10 * time.Second

// RunChild runs a child process in an owned process group recorded in the ledger, killing its process tree on timeout or context cancellation.
func (t *Terminal) RunChild(ctx context.Context, cfg *config.Config, run ChildRun) (ChildResult, error) {
	t.sweepScopes()
	reqR, reqW, err := os.Pipe()
	if err != nil {
		return ChildResult{}, err
	}
	repR, repW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(reqR, reqW)
		return ChildResult{}, err
	}
	cmd := exec.Command(run.Program)
	pipe, err := attachPipe(cmd, repR, reqW)
	if err != nil {
		fsx.CloseAll(reqR, reqW, repR, repW)
		return ChildResult{}, err
	}
	cmd.Args = append(cmd.Args, run.Args(pipe)...)
	cmd.Env = proc.Environ(run.Env)
	cmd.Dir = run.Dir
	cmd.Stdin = strings.NewReader(run.Stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.WaitDelay = childDrain
	NewSession(cmd)
	proc.HideWindow(cmd)
	err = launch(cmd)
	fsx.CloseAll(repR, reqW)
	if err != nil {
		fsx.CloseAll(reqR, repW)
		return ChildResult{}, err
	}
	p := Watch(cmd)
	p.Own(t.Supervisor)
	defer p.Release()
	pid := p.Pid()
	RegisterChild(cfg, pid, run.Purpose)
	defer UnregisterChild(pid)
	serveCtx, stopServe := context.WithCancel(ctx)
	defer stopServe()
	served := make(chan struct{})
	go func() {
		defer close(served)
		run.Serve(serveCtx, reqR, repW)
	}()
	timer := time.NewTimer(run.Timeout)
	defer timer.Stop()
	timedOut := false
	select {
	case <-p.done:
	case <-timer.C:
		timedOut = true
		p.ForceKill()
	case <-ctx.Done():
		p.ForceKill()
	}
	<-p.done
	stopServe()
	fsx.CloseAll(reqR, repW)
	<-served
	return ChildResult{Code: p.code, Stdout: textMode(stdout.Bytes()), Stderr: textMode(stderr.Bytes()), TimedOut: timedOut}, nil
}

// textMode converts bytes to valid UTF-8 with LF line endings.
func textMode(b []byte) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ToValidUTF8(string(b), "�"), "\r\n", "\n"), "\r", "\n")
}
