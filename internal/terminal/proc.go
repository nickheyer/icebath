package terminal

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// HostProc wraps a local child process with a merged stdout/stderr pipe and tracked process tree.
type HostProc struct {
	Cmd  *exec.Cmd
	out  *os.File
	done chan struct{}
	code int
	// Stdin writer completion channel, error message, and write pipe.
	stdinDone chan struct{}
	stdinErr  string
	stdinW    *os.File
	// Tracked process ID registered with the supervisor, or zero after release.
	owned int
	owner *Supervisor
	// Recorded process group ID and leader start timestamp.
	pgid      int
	pgidStart int64
	// Transient systemd scope the command runs in, or empty.
	unit string
	// File on the far side of a backend's exec channel holding the remote shell's pid, or empty.
	pidfile string
}

// Recorded notes the file where the command's remote shell records its pid (RecordExecGroup), so a kill can reach it there.
func (p *HostProc) Recorded(pidfile string) { p.pidfile = pidfile }

// Pidfile returns the file holding the command's remote shell pid, or "".
func (p *HostProc) Pidfile() string { return p.pidfile }

// Scoped records the transient systemd scope the process runs in, stopped after its group is killed so a double-forked descendant
// reparented to init still dies with its cgroup.
func (p *HostProc) Scoped(unit string) { p.unit = unit }

// Start launches cmd with merged stdout/stderr and optional stdin text, under the hold the operating system keeps on the locked skills.
func Start(cmd *exec.Cmd, stdin *string) (*HostProc, error) { return started(cmd, stdin, launch) }

// Carry launches cmd like Start, but outside OS skill-lock protection (for wrapper clients that forward commands to another host or container).
func Carry(cmd *exec.Cmd, stdin *string) (*HostProc, error) { return started(cmd, stdin, carry) }

// outsideKey marks a context so commands launched with it skip OS skill-lock protection.
type outsideKey struct{}

// Outside returns ctx marked so that the command started with it on this computer runs outside the hold the operating system keeps on
// the locked skills: one the user gave the means to gain root, which the hold would take from it.
func Outside(ctx context.Context) context.Context { return context.WithValue(ctx, outsideKey{}, true) }

// StartIn launches cmd via Start, or via Carry when ctx is marked Outside.
func StartIn(ctx context.Context, cmd *exec.Cmd, stdin *string) (*HostProc, error) {
	if ctx.Value(outsideKey{}) != nil {
		return Carry(cmd, stdin)
	}
	return Start(cmd, stdin)
}

// started launches cmd through begin with merged stdout/stderr and optional stdin text.
func started(cmd *exec.Cmd, stdin *string, begin func(*exec.Cmd) error) (*HostProc, error) {
	r, w, err := OutputPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stdout, cmd.Stderr = w, w
	var stdinR, stdinW *os.File
	if stdin != nil {
		if stdinR, stdinW, err = os.Pipe(); err != nil {
			r.Close()
			w.Close()
			return nil, err
		}
		cmd.Stdin = stdinR
	}
	proc.HideWindow(cmd)
	if err := begin(cmd); err != nil {
		r.Close()
		w.Close()
		if stdinR != nil {
			stdinR.Close()
			stdinW.Close()
		}
		return nil, err
	}
	w.Close()
	p := &HostProc{Cmd: cmd, out: r, done: make(chan struct{})}
	p.recordGroup()
	if stdinR != nil {
		stdinR.Close()
		p.feed(stdinW, *stdin)
	}
	go func() {
		defer close(p.done)
		p.code = exitCode(cmd, cmd.Wait())
	}()
	return p, nil
}

// StartTo launches cmd with stdout and stderr written to out and stdin empty. The caller closes its copy of out once StartTo returns;
// the process has no output pipe, so Output returns nil.
func StartTo(cmd *exec.Cmd, out *os.File) (*HostProc, error) {
	cmd.Stdout, cmd.Stderr = out, out
	proc.HideWindow(cmd)
	if err := launch(cmd); err != nil {
		return nil, err
	}
	p := &HostProc{Cmd: cmd, done: make(chan struct{})}
	p.recordGroup()
	go func() {
		defer close(p.done)
		p.code = exitCode(cmd, cmd.Wait())
	}()
	return p, nil
}

// Watch wraps an already-started cmd for supervision, polling, and tree termination.
func Watch(cmd *exec.Cmd) *HostProc {
	return WatchOwned(cmd, nil)
}

// WatchOwned wraps an already-started cmd and registers it with supervisor before cmd.Wait can reap its PID.
func WatchOwned(cmd *exec.Cmd, supervisor *Supervisor) *HostProc {
	enter(cmd)
	p := &HostProc{Cmd: cmd, done: make(chan struct{})}
	if supervisor != nil {
		p.Own(supervisor)
	} else {
		p.recordGroup()
	}
	go func() {
		defer close(p.done)
		p.code = exitCode(cmd, cmd.Wait())
	}()
	return p
}

// recordGroup captures the process group ID and leader start time before cmd.Wait can reap the PID.
func (p *HostProc) recordGroup() {
	pid := p.Pid()
	if pid == 0 {
		return
	}
	if pgid, err := groupOf(pid); err == nil {
		p.pgid = pgid
	}
	if start, ok := StartTime(pid); ok {
		p.pgidStart = start
	}
}

// Follow terminates the process tree if OS skill-lock protection changes past stamp on platforms where live processes cannot be updated.
// Callers observe the exit and can restart the command under the updated lock state.
func (p *HostProc) Follow(stamp uint64) {
	go func() {
		select {
		case <-p.done:
		case <-fence.Moved(stamp):
			p.KillTree()
		}
	}()
}

// feed asynchronously writes data to stdin and closes the pipe, ignoring EPIPE.
func (p *HostProc) feed(w *os.File, data string) {
	p.stdinDone, p.stdinW = make(chan struct{}), w
	go func() {
		defer close(p.stdinDone)
		defer w.Close()
		if _, err := w.WriteString(data); err != nil && !errors.Is(err, os.ErrClosed) && !brokenPipe(err) {
			if path, ok := errors.AsType[*os.PathError](err); ok {
				err = path.Err
			}
			p.stdinErr = err.Error()
		}
	}()
}

// exitCode returns the exit code or negative signal number for a completed process.
func exitCode(cmd *exec.Cmd, err error) int {
	if state := cmd.ProcessState; state != nil {
		if code := state.ExitCode(); code >= 0 {
			return code
		}
		if sig := signalOf(state); sig > 0 {
			return -sig
		}
	}
	if err != nil {
		return 1
	}
	return 0
}

// Done is closed when the process exits.
func (p *HostProc) Done() <-chan struct{} { return p.done }

func (p *HostProc) Poll() (int, bool) {
	select {
	case <-p.done:
		return p.code, true
	default:
		return 0, false
	}
}

// Kill sends an immediate kill signal to the process.
func (p *HostProc) Kill() error {
	if p.Cmd.Process == nil {
		return nil
	}
	return p.Cmd.Process.Kill()
}

func (p *HostProc) Wait(timeout time.Duration) (int, error) {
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

func (p *HostProc) Output() *os.File { return p.out }

func (p *HostProc) Pid() int {
	if p.Cmd.Process == nil {
		return 0
	}
	return p.Cmd.Process.Pid
}

// Piped reports whether the process was started with an open stdin pipe.
func (p *HostProc) Piped() bool { return p.stdinDone != nil }

// joinStdin waits up to timeout for the stdin writer, closing the pipe to unblock stuck writers.
func (p *HostProc) joinStdin(timeout time.Duration) string {
	if p.stdinDone == nil {
		return ""
	}
	select {
	case <-p.stdinDone:
		return p.stdinErr
	case <-time.After(timeout):
	}
	p.stdinW.Close()
	select {
	case <-p.stdinDone:
		return p.stdinErr
	case <-time.After(time.Second):
		return ""
	}
}

// Own registers the process with the supervisor so its group or job object terminates with icebath.
func (p *HostProc) Own(s *Supervisor) {
	pid := p.Pid()
	if pid == 0 {
		return
	}
	s.Own(pid)
	p.owned, p.owner = pid, s
	if p.pgid == 0 {
		p.recordGroup()
	}
}

// Release unregisters the process from the supervisor.
func (p *HostProc) Release() {
	if owned := p.owned; owned != 0 {
		p.owned = 0
		p.owner.Release(owned)
	}
}

// KillTree terminates the process and its descendants (SIGTERM, then SIGKILL after 1s).
func (p *HostProc) KillTree() {
	if err := killTree(p); err != nil {
		p.Kill()
	}
	if p.unit != "" && !stopUnit(p.unit) {
		log.Debug().Str("unit", p.unit).Msg("Foreground scope could not be stopped, so its survivors may outlive the command")
	}
}

// ForceKill immediately terminates the process tree without grace, and its scope without waiting, since icebath exits next.
func (p *HostProc) ForceKill() {
	forceKillTree(p)
	if p.unit != "" {
		stopUnitAsync(p.unit, "SIGKILL")
	}
}

// HostProcs implements Runner Kill, ForceKill, and Finish for local HostProc instances.
type HostProcs struct{}

// Kill terminates the command's process group and any escaped descendants.
func (HostProcs) Kill(p Proc) {
	if host, ok := p.(*HostProc); ok {
		host.KillTree()
		return
	}
	p.Kill()
}

func (HostProcs) ForceKill(p Proc) {
	if host, ok := p.(*HostProc); ok {
		host.ForceKill()
		return
	}
	p.Kill()
}

// Finish releases the process from supervisor tracking.
func (HostProcs) Finish(p Proc) {
	if host, ok := p.(*HostProc); ok {
		host.Release()
	}
}

// FuncProc adapts an in-process SDK callback to the Proc interface via an output pipe.
type FuncProc struct {
	cancel func()
	done   chan struct{}
	code   int
	out    *os.File
	pid    int
}

// Synthetic PID counter for FuncProc instances.
var funcProcs atomic.Int64

// NewFuncProc executes run in a goroutine and streams its output through a pipe (panics exit with code 1).
func NewFuncProc(run func() (string, int), cancel func()) (*FuncProc, error) {
	r, w, err := OutputPipe()
	if err != nil {
		return nil, err
	}
	p := &FuncProc{cancel: cancel, done: make(chan struct{}), out: r, pid: int(funcProcs.Add(1))}
	go func() {
		defer close(p.done)
		defer w.Close()
		output, code, ok := call(run)
		if !ok {
			p.code = 1
			return
		}
		p.code = code
		w.WriteString(strings.TrimPrefix(output, "\ufeff"))
	}()
	return p, nil
}

func call(run func() (string, int)) (output string, code int, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	output, code = run()
	return output, code, true
}

func (p *FuncProc) Output() *os.File { return p.out }
func (p *FuncProc) Pid() int         { return p.pid }

// Done is closed when the backend call returns.
func (p *FuncProc) Done() <-chan struct{} { return p.done }

func (p *FuncProc) Poll() (int, bool) {
	select {
	case <-p.done:
		return p.code, true
	default:
		return 0, false
	}
}

// Kill invokes the cancellation callback for the backend call.
func (p *FuncProc) Kill() error {
	if p.cancel != nil {
		func() {
			defer func() { recover() }()
			p.cancel()
		}()
	}
	return nil
}

func (p *FuncProc) Wait(timeout time.Duration) (int, error) {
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
