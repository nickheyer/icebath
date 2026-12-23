// Package runtime runs program-based extensions, communicating over stdin/stdout in an isolated process group supervised by the terminal host.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lotekrelay/icebath/v2/internal/extensions"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// grace is how long a program has to exit after closing stdin before its process tree is killed.
const grace = 3 * time.Second

// drain is how long the stdout and stderr pipes remain open after exit for their readers to finish reading what the program left
// in them, and how long the log copier then has to end once its pipe is closed.
var drain = 3 * time.Second

// purpose labels extension child processes in the process registry.
const purpose = "extension"

// Register registers the program extension runtime with the extension registry.
func Register(registry *extensions.Registry, tm *terminal.Terminal) {
	registry.Register(extensions.Parts{Run: []extensions.Runtime{program{registry: registry, supervisor: tm.Supervisor}}})
}

type program struct {
	// registry provides access to profile configuration via its host.
	registry   *extensions.Registry
	supervisor *terminal.Supervisor
}

func (program) Name() string { return extensions.Program }

func (r program) Start(_ context.Context, spec extensions.Spec) (extensions.Process, error) {
	if len(spec.Entry) == 0 {
		return nil, errors.New("missing entry program")
	}
	entry := filepath.Join(spec.Dir, filepath.FromSlash(spec.Entry[0]))
	if !fsx.IsFile(entry) {
		return nil, fmt.Errorf("entry program %s does not exist", spec.Entry[0])
	}
	argv := slices.Concat(spec.Launcher, []string{entry}, spec.Entry[1:])
	cmd := exec.Command(lookup(argv[0], spec.Env), argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir, cmd.Env = spec.Dir, spec.Env
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(inR, inW)
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(inR, inW, outR, outW)
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, errW
	terminal.NewSession(cmd)
	// An extension acts for the agent, so it starts under the hold the operating system keeps on the locked skills, and where that hold
	// cannot reach a running process a lock change ends it, which the extensions host answers by starting it again.
	stamp := fence.Stamp()
	err = fence.Start(cmd)
	fsx.CloseAll(inR, outW, errW)
	if err != nil {
		fsx.CloseAll(inW, outR, errR)
		return nil, err
	}
	tree := terminal.Watch(cmd)
	tree.Follow(stamp)
	if r.supervisor != nil {
		tree.Own(r.supervisor)
	}
	if host := r.registry.Host(); host != nil {
		terminal.RegisterChild(host.Config(spec.Profile), tree.Pid(), purpose)
	}
	logs := spec.Log
	if logs == nil {
		logs = io.Discard
	}
	drained := make(chan struct{})
	p := &process{tree: tree, in: inW, out: outR, errs: errR, read: make(chan struct{}), drained: drained, done: make(chan struct{})}
	go func() {
		defer close(drained)
		io.Copy(logs, errR)
	}()
	go p.wait()
	return p, nil
}

// lookup resolves a binary name using PATH from env, falling back to name if not found.
func lookup(name string, env []string) string {
	path, exact := "", false
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		switch {
		case key == "PATH":
			path, exact = value, true
		case !exact && strings.EqualFold(key, "PATH"):
			path = value
		}
	}
	if program := packages.Which(name, path); program != "" {
		return program
	}
	return name
}

// process wraps a running program extension process and its stdio pipes.
type process struct {
	tree *terminal.HostProc
	// Stdin, stdout, and stderr pipes connected to the child process.
	in, out, errs *os.File
	// read closes when the reader of stdout, the protocol stream, reached its end: the first Read that returns an error, end of file
	// included.
	read  chan struct{}
	ended sync.Once
	// drained closes when the copier of stderr into the log returned.
	drained chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	// killed is true when Stop terminated the process after grace expired.
	killed bool
	err    error
	stop   sync.Once
}

// Read reads the program's standard output, and marks the stream read to its end when the pipe gives an error, end of file included.
func (p *process) Read(data []byte) (int, error) {
	n, err := p.out.Read(data)
	if err != nil {
		p.ended.Do(func() { close(p.read) })
	}
	return n, err
}

func (p *process) Write(data []byte) (int, error) { return p.in.Write(data) }
func (p *process) Done() <-chan struct{}          { return p.done }

func (p *process) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// wait waits for exit, kills remaining descendants, lets stdout/stderr pipe readers drain, releases tracking, and closes done.
func (p *process) wait() {
	pid := p.tree.Pid()
	code, _ := p.tree.Wait(0)
	p.mu.Lock()
	if code != 0 && !p.killed {
		p.err = exited(code)
	}
	p.mu.Unlock()
	p.tree.KillTree()
	// Allow pipe readers to drain final stdout protocol frames and stderr logs written right before exit (bounded by drain).
	// Closing stdout early aborts frame reads and causes pending calls to fail with a closed connection error.
	timer := time.NewTimer(drain)
	for read, drained := p.read, p.drained; read != nil || drained != nil; {
		select {
		case <-read:
			read = nil
		case <-drained:
			drained = nil
		case <-timer.C:
			read, drained = nil, nil
		}
	}
	timer.Stop()
	fsx.CloseAll(p.in, p.out, p.errs)
	// Closing its pipe ends the log copier at once, unless the log it writes into is stuck, which must not keep done from closing.
	late := time.NewTimer(drain)
	select {
	case <-p.drained:
	case <-late.C:
	}
	late.Stop()
	terminal.UnregisterChild(pid)
	p.tree.Release()
	close(p.done)
}

// exited formats a non-zero exit code or signal into an error.
func exited(code int) error {
	if code < 0 {
		return fmt.Errorf("terminated by signal %d", -code)
	}
	return fmt.Errorf("exited with code %d", code)
}

// Stop closes stdin to signal shutdown and kills the process tree if grace expires.
func (p *process) Stop() error {
	p.stop.Do(func() {
		p.in.Close()
		select {
		case <-p.done:
		case <-time.After(grace):
			p.mu.Lock()
			p.killed = true
			p.mu.Unlock()
			p.tree.KillTree()
		}
	})
	<-p.done
	return nil
}
