package speech

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/proc"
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

// Worker manages a long-lived local Python subprocess communicating via JSON lines.
type Worker struct {
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	out    *bufio.Reader
	closed bool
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
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
			log.Debug().Msgf("[%s] %s", extra, lines.Text())
		}
		if err := lines.Err(); err != nil {
			log.Debug().Msgf("[%s] stopped reading worker errors: %s", extra, err)
		}
	}()
	return &Worker{cmd: cmd, stdin: stdin, out: bufio.NewReader(stdout)}, nil
}

// Ask sends a JSON request line to the worker and decodes the response line into reply.
func (w *Worker) Ask(request, reply any) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return errors.New("local model was released")
	}
	line, err := json.Marshal(request)
	if err != nil {
		return err
	}
	if _, err := w.stdin.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("local engine process exited: %w", err)
	}
	raw, err := w.out.ReadBytes('\n')
	if err != nil {
		return fmt.Errorf("local engine process exited: %w", err)
	}
	return json.Unmarshal(raw, reply)
}

// Close closes stdin and waits up to 5 seconds for the worker to exit before killing it.
func (w *Worker) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	w.stdin.Close()
	done := make(chan struct{})
	go func() {
		w.cmd.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		w.cmd.Process.Kill()
		<-done
	}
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
