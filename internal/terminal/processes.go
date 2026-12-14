package terminal

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How long a stopped long-lived process gets to exit before its client is killed outright.
const processStopWait = 5 * time.Second

// ProcessRef names a long-lived process: the hosted sandbox it was started in (empty for a profile on this computer) and its name there.
type ProcessRef struct {
	Sandbox string
	Name    string
}

// ProcessStream is a long-lived process with both stdio pipes open as bytes.
type ProcessStream struct {
	Ref    ProcessRef
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	done   <-chan struct{}
	code   func() int
}

// NewProcessStream builds the stream a backend implementing Processor returns; done closes when the process exits and code reports its
// exit status after that.
func NewProcessStream(ref ProcessRef, stdin io.WriteCloser, stdout io.ReadCloser, done <-chan struct{}, code func() int) *ProcessStream {
	return &ProcessStream{Ref: ref, Stdin: stdin, Stdout: stdout, done: done, code: code}
}

// Poll returns the exit code and true once the process has exited.
func (s *ProcessStream) Poll() (int, bool) {
	select {
	case <-s.done:
		return s.code(), true
	default:
		return 0, false
	}
}

// Done is closed when the process exits.
func (s *ProcessStream) Done() <-chan struct{} { return s.done }

// Processor is an Environment that keeps long-lived processes by name, such as a stdio MCP server the agent talks to across calls. A
// backend that runs processes outside this computer's reach (a hosted sandbox, a client's own machine) implements it itself; the shared
// shell implementation serves every other backend through StartProcess, AttachProcess and StopProcess.
type Processor interface {
	// StartProcess starts argv as the long-lived process name with vars exported, refusing a name that is still running.
	StartProcess(ctx context.Context, name string, argv []string, vars map[string]string) (*ProcessStream, error)
	// AttachProcess returns the running process name started earlier, or nil.
	AttachProcess(ctx context.Context, name string) *ProcessStream
	// StopProcess stops name and its process tree, reporting whether it was running.
	StopProcess(ctx context.Context, name string) bool
}

// Launcher is an Environment that runs long-lived processes as host processes with its command environment.
type Launcher interface {
	// Launch returns the host command for argv with vars added to the environment commands get.
	Launch(argv []string, vars map[string]string) (Command, error)
}

// ProcessRunningError reports a start of a long-lived process whose name is still running.
type ProcessRunningError struct {
	Name string
}

func (e *ProcessRunningError) Error() string {
	return "A long-lived process named " + e.Name + " is already running. Attach to it instead of starting it again."
}

// StartProcess starts argv inside env as the long-lived process name, with stdin and stdout open. A record left over from a process
// that already exited is reaped before the new process takes the name, so its children and pipes are not orphaned.
func StartProcess(ctx context.Context, env Environment, name string, argv []string, vars map[string]string) (*ProcessStream, error) {
	if len(argv) == 0 {
		return nil, errors.New("A long-lived process needs a program to run.")
	}
	if p, ok := env.(Processor); ok {
		return p.StartProcess(ctx, name, argv, vars)
	}
	owner, ok := env.(processOwner)
	if !ok {
		return nil, unkept(env)
	}
	return owner.processes().start(ctx, env, name, argv, vars)
}

// AttachProcess returns the running long-lived process ref started earlier in env, or nil. A reference naming another sandbox is refused.
func AttachProcess(ctx context.Context, env Environment, sandbox string, ref ProcessRef) (*ProcessStream, error) {
	if ref.Sandbox != sandbox {
		return nil, errForeignProcess
	}
	if p, ok := env.(Processor); ok {
		return p.AttachProcess(ctx, ref.Name), nil
	}
	if owner, ok := env.(processOwner); ok {
		return owner.processes().attach(ref.Name), nil
	}
	return nil, nil
}

// StopProcess stops the long-lived process ref in env and its whole tree, reporting whether it was running. A reference naming another
// sandbox is refused.
func StopProcess(ctx context.Context, env Environment, sandbox string, ref ProcessRef) (bool, error) {
	if ref.Sandbox != sandbox {
		return false, errForeignProcess
	}
	if p, ok := env.(Processor); ok {
		return p.StopProcess(ctx, ref.Name), nil
	}
	if owner, ok := env.(processOwner); ok {
		return owner.processes().stop(ctx, ref.Name), nil
	}
	return false, nil
}

// errForeignProcess refuses a process reference that names another agent's sandbox.
var errForeignProcess = errors.New("That process belongs to another agent's sandbox, so it cannot be reached from here.")

// unkept explains that env can neither launch host processes nor run a client into its sandbox.
func unkept(env Environment) error {
	return fmt.Errorf("The %s sandbox cannot keep a long-lived process running. Use a sandbox that streams commands, such as this computer, "+
		"Docker, Singularity or SSH.", env.Backend())
}

// processOwner is an environment holding a table of long-lived processes (the shared Shell).
type processOwner interface {
	processes() *processTable
}

// longLived is one long-lived process an environment started.
type longLived struct {
	stdin  io.WriteCloser
	stdout io.ReadCloser
	done   <-chan struct{}
	code   func() int
	// Sandbox file holding the service's pid and start time, or empty for a process on this computer.
	pidfile string
	// Stops the local process (the host process group, or the client of the sandbox exec channel).
	kill func()
	// Releases a host process group from supervision once it is stopped, or nil.
	release func()
}

func (l *longLived) running() bool {
	select {
	case <-l.done:
		return false
	default:
		return true
	}
}

func (l *longLived) stream(name string) *ProcessStream {
	return &ProcessStream{Ref: ProcessRef{Name: name}, Stdin: l.stdin, Stdout: l.stdout, done: l.done, code: l.code}
}

// processTable holds an environment's long-lived processes by name.
type processTable struct {
	mu    sync.Mutex
	table map[string]*longLived
	// Runs a short command inside the environment, used to stop a service by its recorded pid.
	run func(ctx context.Context, command string) error
	// Supervisor owning host process groups so they die with icebath.
	supervisor *Supervisor
}

// start spawns name, keeping a stale record until the new process is running and reaping it afterwards.
func (t *processTable) start(ctx context.Context, env Environment, name string, argv []string, vars map[string]string) (*ProcessStream, error) {
	t.mu.Lock()
	if running := t.table[name]; running != nil && running.running() {
		t.mu.Unlock()
		return nil, &ProcessRunningError{Name: name}
	}
	stale := t.table[name]
	spawned, err := t.spawn(env, argv, vars)
	if err != nil {
		t.mu.Unlock()
		return nil, err
	}
	if t.table == nil {
		t.table = map[string]*longLived{}
	}
	t.table[name] = spawned
	t.mu.Unlock()
	if stale != nil {
		t.reap(ctx, stale)
	}
	return spawned.stream(name), nil
}

func (t *processTable) attach(name string) *ProcessStream {
	t.mu.Lock()
	l := t.table[name]
	t.mu.Unlock()
	if l == nil || !l.running() {
		return nil
	}
	return l.stream(name)
}

func (t *processTable) stop(ctx context.Context, name string) bool {
	t.mu.Lock()
	l := t.table[name]
	delete(t.table, name)
	t.mu.Unlock()
	if l == nil {
		return false
	}
	running := l.running()
	t.reap(ctx, l)
	return running
}

// stopAll stops and reaps every long-lived process the environment started.
func (t *processTable) stopAll(ctx context.Context) {
	t.mu.Lock()
	all := t.table
	t.table = nil
	t.mu.Unlock()
	for _, l := range all {
		t.reap(ctx, l)
	}
}

// spawn starts argv on this computer for a Launcher, or inside the sandbox through its exec prefix with the service's pid recorded there.
func (t *processTable) spawn(env Environment, argv []string, vars map[string]string) (*longLived, error) {
	if launcher, ok := env.(Launcher); ok {
		command, err := launcher.Launch(argv, vars)
		if err != nil {
			return nil, err
		}
		return t.spawnHost(command)
	}
	prefix := ExecPrefix(env, "", true)
	if prefix == nil {
		return nil, unkept(env)
	}
	pidfile := strings.TrimRight(env.TempDir(), "/") + "/icebath_llp_" + strs.Random(16) + ".pid"
	// The wrapper records its own pid and start time (field 22 of /proc/<pid>/stat, the 20th after the last ")") before it execs the
	// service, so the stop signals the service even after the local client died, and never a process that reused the pid.
	record := `echo $$ $({ read -r s < /proc/$$/stat; } 2>/dev/null; s=${s##*\)}; set -- $s; echo "${20:-}") > ` + strs.Quote(pidfile) +
		" 2>/dev/null"
	wrapper := append([]string{"/bin/sh", "-c", record + `; exec "$@"`, "sh"}, argv...)
	s, err := OpenStream(env, wrapper, vars, "", nil)
	if err != nil {
		return nil, err
	}
	return &longLived{stdin: s.Stdin, stdout: s.Stdout, done: s.proc.done, code: func() int { return s.proc.code }, pidfile: pidfile,
		kill: func() { s.Kill() }}, nil
}

// spawnHost starts a host command in its own process group owned by the supervisor, with stdin and stdout as pipes.
func (t *processTable) spawnHost(command Command) (*longLived, error) {
	cmd := exec.Command(command.Argv[0], command.Argv[1:]...)
	cmd.Dir, cmd.Env = command.Dir, command.Env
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
	cmd.Stdin, cmd.Stdout = stdinR, stdoutW
	NewSession(cmd)
	proc.HideWindow(cmd)
	if err := launch(cmd); err != nil {
		for _, f := range []*os.File{stdinR, stdinW, stdoutR, stdoutW} {
			f.Close()
		}
		return nil, err
	}
	stdinR.Close()
	stdoutW.Close()
	p := &HostProc{Cmd: cmd, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.code = exitCode(cmd, cmd.Wait())
	}()
	if t.supervisor != nil {
		p.Own(t.supervisor)
	}
	return &longLived{stdin: stdinW, stdout: stdoutR, done: p.done, code: func() int { return p.code }, kill: p.KillTree,
		release: p.Release}, nil
}

// reap stops a service inside the sandbox by its recorded pid, kills the local process tree, waits for it, closes its pipes and
// releases a host group from supervision.
func (t *processTable) reap(ctx context.Context, l *longLived) {
	if l.pidfile != "" && t.run != nil {
		if err := t.run(context.WithoutCancel(ctx), serviceStop(l.pidfile)); err != nil {
			log.Warn().Err(err).Str("pidfile", l.pidfile).Msg("Stopping a long-lived service inside its sandbox failed")
		}
	}
	if l.running() || l.release != nil {
		l.kill()
	}
	select {
	case <-l.done:
	case <-time.After(processStopWait):
		l.kill()
		select {
		case <-l.done:
		case <-time.After(processStopWait):
		}
	}
	l.stdin.Close()
	l.stdout.Close()
	if l.release != nil {
		l.release()
	}
}

// serviceStop returns the POSIX sh command that stops the service whose pid and start time the wrapper recorded in pidfile. Only a plain
// decimal pid above 1 is signalled, and only while its start time still matches; errexit is off so a set -e cannot skip the cleanup.
func serviceStop(pidfile string) string {
	return "(set +e; f=" + strs.Quote(pidfile) + `; p=; t=; { read -r p t < "$f"; } 2>/dev/null; ` +
		`case "$p" in ""|*[!0-9]*) p=;; esac; [ -n "$p" ] && [ "$p" -gt 1 ] 2>/dev/null || p=; ` +
		`if [ -n "$p" ] && [ -n "$t" ]; then c=$(cat /proc/"$p"/stat 2>/dev/null); c=${c##*\)}; set -- $c; [ "${20:-}" = "$t" ] || p=; fi; ` +
		`if [ -n "$p" ]; then pkill -TERM -P $p 2>/dev/null; kill -TERM $p 2>/dev/null; fi; rm -f "$f")`
}
