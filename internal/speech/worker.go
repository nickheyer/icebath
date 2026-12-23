package speech

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// ShortEspeak copies eSpeak NG data to a short temp path when its path exceeds 150 bytes, avoiding a C library path limit.
const ShortEspeak = `
def short_espeak_data(data):
    import shutil, tempfile
    import hashlib
    if not data or len(data) < 150:
        return data
    tag = hashlib.sha256(data.encode()).hexdigest()[:16]
    short = os.path.join(tempfile.gettempdir(), "icebath-espeak-ng-data-" + tag)
    if not os.path.isfile(os.path.join(short, "phontab")):
        staging = short + ".%d" % os.getpid()
        shutil.copytree(data, staging)
        try:
            os.replace(staging, short)
        except OSError:
            shutil.rmtree(staging, ignore_errors=True)
    return short
`

// workerCloseGrace is how long Close waits after closing stdin before killing the worker subprocess.
const workerCloseGrace = 5 * time.Second

// Worker manages a long-lived local Python subprocess communicating via JSON lines. The subprocess and everything it starts are one
// process tree, which ends as a whole when the subprocess exits or is killed.
type Worker struct {
	gate            chan struct{}
	tree            *proc.Tree
	stdin           io.WriteCloser
	stdout          io.Closer
	out             *bufio.Reader
	done            chan struct{}
	closed          atomic.Bool
	closeStdinOnce  sync.Once
	closeStdoutOnce sync.Once
	killOnce        sync.Once
	closeGrace      time.Duration
}

// Worker starts script inside the provisioned Python environment for extra with optional env overrides.
func (j *Job) Worker(extra, script string, env map[string]string) (*Worker, error) {
	python, err := j.Python(extra)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(python, "-c", script)
	cmd.Env = j.Environ(env)
	proc.HideWindow(cmd)
	return startWorker(cmd, extra)
}

// startWorker launches cmd as a process tree with OS pipes and starts stderr logging and process-exit tracking goroutines.
// Using os.Pipe avoids racing cmd.Wait against active stdout reads when tracking subprocess liveness. Once the subprocess exits, what
// it started is ended with it, so nothing it left behind keeps running or holds its pipes open.
func startWorker(cmd *exec.Cmd, label string) (*Worker, error) {
	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		return nil, err
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		return nil, err
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	tree := &proc.Tree{}
	if err := tree.Start(cmd); err != nil {
		tree.Close()
		stdinR.Close()
		stdinW.Close()
		stdoutR.Close()
		stdoutW.Close()
		stderrR.Close()
		stderrW.Close()
		return nil, err
	}
	stdinR.Close()
	stdoutW.Close()
	stderrW.Close()

	done := make(chan struct{})
	go func() {
		defer stderrR.Close()
		lines := bufio.NewScanner(stderrR)
		for lines.Scan() {
			log.Debug().Msgf("[%s] %s", label, lines.Text())
		}
		if err := lines.Err(); err != nil {
			log.Debug().Msgf("[%s] stopped reading worker errors: %s", label, err)
		}
	}()
	go func() {
		_ = tree.Wait()
		_ = tree.Close()
		close(done)
	}()

	gate := make(chan struct{}, 1)
	gate <- struct{}{}
	return &Worker{
		gate:       gate,
		tree:       tree,
		stdin:      stdinW,
		stdout:     stdoutR,
		out:        bufio.NewReader(stdoutR),
		done:       done,
		closeGrace: workerCloseGrace,
	}, nil
}

func (w *Worker) closeStdin() {
	w.closeStdinOnce.Do(func() {
		_ = w.stdin.Close()
	})
}

func (w *Worker) closeStdout() {
	w.closeStdoutOnce.Do(func() {
		_ = w.stdout.Close()
	})
}

// kill ends the subprocess and everything it started.
func (w *Worker) kill() {
	w.killOnce.Do(func() {
		_ = w.tree.Kill()
	})
}

// Alive reports whether the worker has not been closed and its subprocess is still running.
func (w *Worker) Alive() bool {
	if w.closed.Load() {
		return false
	}
	select {
	case <-w.done:
		return false
	default:
		return true
	}
}

// Ask sends a JSON request line to the worker and decodes the response line into reply.
// If ctx is canceled while waiting on the worker, the subprocess is killed and marked closed. Nobody reads that request's reply, so
// the pipe it would arrive on closes at once, which ends the read even where something the subprocess started left its process tree
// and still holds the other end open.
func (w *Worker) Ask(ctx context.Context, request, reply any) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-w.gate:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { w.gate <- struct{}{} }()
	if w.closed.Load() {
		return errors.New("local model was released")
	}
	select {
	case <-w.done:
		return errors.New("local engine process exited")
	default:
	}
	line, err := json.Marshal(request)
	if err != nil {
		return err
	}
	type result struct {
		raw []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		if _, err := w.stdin.Write(append(line, '\n')); err != nil {
			ch <- result{err: fmt.Errorf("local engine process exited: %w", err)}
			return
		}
		raw, err := w.out.ReadBytes('\n')
		if err != nil {
			ch <- result{err: fmt.Errorf("local engine process exited: %w", err)}
			return
		}
		ch <- result{raw: raw}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			return res.err
		}
		return json.Unmarshal(res.raw, reply)
	case <-ctx.Done():
		w.closed.Store(true)
		w.closeStdin()
		w.kill()
		w.closeStdout()
		<-w.done
		<-ch
		return ctx.Err()
	}
}

// Close marks the worker closed, closes stdin, kills the subprocess if it does not exit within the grace period, and waits for any
// in-flight request. The subprocess and what it started are gone by then, so that request reads the reply written before the exit or
// the end of the pipe. Something the subprocess started that left its process tree can hold the pipe open with nothing more to say, so
// a read that has not ended within another grace period is ended by closing the pipe.
func (w *Worker) Close() {
	w.closed.Store(true)
	w.closeStdin()
	grace := w.closeGrace
	if grace <= 0 {
		grace = workerCloseGrace
	}
	exiting := time.NewTimer(grace)
	defer exiting.Stop()
	select {
	case <-w.done:
	case <-exiting.C:
		w.kill()
		<-w.done
	}
	reading := time.NewTimer(grace)
	defer reading.Stop()
	select {
	case <-w.gate:
	case <-reading.C:
		w.closeStdout()
		<-w.gate
	}
	w.closeStdout()
	w.gate <- struct{}{}
}

// Helper runs a short-lived Python script using the provisioned extra interpreter within timeout.
func (j *Job) Helper(ctx context.Context, extra string, args []string, timeout time.Duration) (string, string, int, error) {
	python, err := j.Python(extra)
	if err != nil {
		return "", "", 0, err
	}
	captured, err := Run(ctx, append([]string{python}, args...), timeout, j.Environ(nil))
	if captured == nil {
		return "", "", 0, err
	}
	return captured.Stdout, captured.Stderr, captured.Code, nil
}
