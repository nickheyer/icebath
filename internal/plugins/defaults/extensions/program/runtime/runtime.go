// Package runtime runs extensions of the form program: a program of the extension's folder that speaks the protocol on its standard input
// and output, started under the launcher the settings name in a process tree of its own, which ends with it and with icebath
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

	"github.com/nickheyer/icebath/v2/internal/extensions"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// Time a program gets to end on its own once its input closed, before its whole tree is killed
	grace = 3 * time.Second
	// Time what is left of its output gets to be read once it ended, before the pipes a process that escaped its tree holds are closed
	drain = 3 * time.Second
)

// What a program is recorded as in the ledger of the processes icebath started
const purpose = "extension"

// Registers the runtime of programs, each owned by the supervisor of the terminal so it dies with icebath however icebath ends
func Register(registry *extensions.Registry, tm *terminal.Terminal) {
	registry.Register(extensions.Parts{Run: []extensions.Runtime{program{registry: registry, supervisor: tm.Supervisor}}})
}

type program struct {
	// Registry the runtime is in, through whose host the settings of a profile are read
	registry   *extensions.Registry
	supervisor *terminal.Supervisor
}

func (program) Name() string { return extensions.Program }

func (r program) Start(_ context.Context, spec extensions.Spec) (extensions.Process, error) {
	if len(spec.Entry) == 0 {
		return nil, errors.New("it names no program")
	}
	entry := filepath.Join(spec.Dir, filepath.FromSlash(spec.Entry[0]))
	if !fsx.IsFile(entry) {
		return nil, fmt.Errorf("its program %s is not there", spec.Entry[0])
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
	err = cmd.Start()
	fsx.CloseAll(inR, outW, errW)
	if err != nil {
		fsx.CloseAll(inW, outR, errR)
		return nil, err
	}
	tree := terminal.Watch(cmd)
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
	p := &process{tree: tree, in: inW, out: outR, errs: errR, done: make(chan struct{})}
	go io.Copy(logs, errR)
	go p.wait()
	return p, nil
}

// Program a bare name runs on the search path of the environment it gets, the name itself when that path has none of it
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

// An extension's program as it runs
type process struct {
	tree *terminal.HostProc
	// Its standard input, output and error as icebath holds them
	in, out, errs *os.File
	done          chan struct{}
	mu            sync.Mutex
	// Killed by Stop once its grace ran out, so how it ended is no failure of its own
	killed bool
	err    error
	stop   sync.Once
}

func (p *process) Read(data []byte) (int, error)  { return p.out.Read(data) }
func (p *process) Write(data []byte) (int, error) { return p.in.Write(data) }
func (p *process) Done() <-chan struct{}          { return p.done }

func (p *process) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Waits for the program to end, then ends what it started, which lets its pipes close, and lets go of the pipes once what is left of them
// had its time to be read
func (p *process) wait() {
	code, _ := p.tree.Wait(0)
	p.mu.Lock()
	if code != 0 && !p.killed {
		p.err = exited(code)
	}
	p.mu.Unlock()
	p.tree.KillTree()
	p.tree.Release()
	close(p.done)
	time.Sleep(drain)
	fsx.CloseAll(p.in, p.out, p.errs)
}

// Why a program ended with the code
func exited(code int) error {
	if code < 0 {
		return fmt.Errorf("signal %d ended it", -code)
	}
	return fmt.Errorf("it exited with code %d", code)
}

// Closes its input, which tells the program to end, and kills its whole tree once the grace runs out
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
