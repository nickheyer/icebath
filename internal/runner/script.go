package runner

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	profileconfig "github.com/nickheyer/icebath/v2/internal/profile/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Most output of a program that is kept, the rest cut
const maxOutput = 64 << 10

// Folder of the profile the scripts of automations are kept in, scheduled jobs' and webhooks', which no such script reaches outside of
func Scripts(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "scripts")
}

// Path of a script inside the scripts folder of the profile, or why it can't run
func scriptPath(cfg *config.Config, script string) (string, error) {
	dir := Scripts(cfg)
	if strings.ContainsRune(script, 0) {
		return "", errors.New("The script's path holds a NUL character.")
	}
	path := fsx.ExpandHome(strings.TrimSpace(script))
	if path == "" {
		return "", errors.New("No script was named.")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("There is no script %s. Scripts are kept in %s.", script, dir)
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil || !fsx.Within(resolved, root) {
		return "", fmt.Errorf("The script %s is outside %s, where scripts must be kept.", script, dir)
	}
	if !fsx.IsFile(resolved) {
		return "", fmt.Errorf("The script %s is not a file.", script)
	}
	return resolved, nil
}

// Words that run the script of the profile's scripts folder: bash for .sh and .bash, the interpreter given, python3 for .py, each found on
// the search path of the profile's environment the script runs with, the file itself when it may be run. Or why it can't run
func (r *Runner) Script(cfg *config.Config, script, interpreter string) ([]string, error) {
	path, err := scriptPath(cfg, script)
	if err != nil {
		return nil, err
	}
	env := r.terminal.ChildEnv(cfg, nil)
	key, _ := terminal.PathKey(env)
	switch strings.ToLower(filepath.Ext(path)) {
	case ".sh", ".bash":
		bash := packages.Which("bash", env[key])
		if bash == "" {
			return nil, errors.New("The script needs bash, which is not installed.")
		}
		return []string{bash, path}, nil
	}
	if interpreter = strings.TrimSpace(interpreter); interpreter != "" {
		program := fsx.ExpandHome(interpreter)
		// A path of the interpreter that is not whole is read from the scripts folder, as the script's own is, never from where icebath started
		if strings.ContainsAny(program, `/\`) && !filepath.IsAbs(program) {
			program = filepath.Join(Scripts(cfg), program)
		}
		found := packages.Which(program, env[key])
		if found == "" {
			return nil, fmt.Errorf("The interpreter %s is not there.", interpreter)
		}
		return []string{found, path}, nil
	}
	if strings.ToLower(filepath.Ext(path)) == ".py" {
		for _, name := range []string{"python3", "python"} {
			if python := packages.Which(name, env[key]); python != "" {
				return []string{python, path}, nil
			}
		}
		return nil, errors.New("The script needs python3, which is not installed.")
	}
	if fsx.Executable(path) {
		return []string{path}, nil
	}
	return nil, errors.New("icebath can't tell how to run the script. Use a .sh or .py extension, make it executable, or set an interpreter.")
}

// One run of a program of this computer for an automation, such as a job's script or the gh of a delivery
type Process struct {
	// Program and its arguments
	Argv []string
	// What a user calls it in a failure, such as the script's name. The program's name when empty
	Name string
	// Folder it runs in, the profile's own when empty
	Dir string
	// Variables it gets over the profile's environment as its commands get it
	Env map[string]string
	// What it reads on its input
	Input []byte
	// Longest it may run
	Limit time.Duration
	// What the list of processes of icebath calls it
	Purpose string
}

// What a program wrote, out and err cut to their limit and made valid text
type Ran struct {
	Out, Err string
	Code     int
}

// Runs the program to its end in a process group of its own with the profile's environment, the profile named in it, its whole tree
// ended when it runs past its limit, the context ends or icebath dies: what it wrote, and an error when it could not start, ran past its
// limit or exited with a code other than zero
func (r *Runner) Exec(ctx context.Context, cfg *config.Config, p Process) (Ran, error) {
	if len(p.Argv) == 0 {
		return Ran{}, errors.New("No program was named.")
	}
	extra := map[string]string{profileconfig.ActiveEnv: cfg.Profile()}
	for name, value := range p.Env {
		extra[name] = value
	}
	name := cmp.Or(p.Name, filepath.Base(p.Argv[0]))
	env := r.terminal.ChildEnv(cfg, extra)
	cmd := exec.Command(packages.Lookup(p.Argv[0], env), p.Argv[1:]...)
	cmd.Dir = cmp.Or(fsx.ExpandHome(p.Dir), cfg.ProfileDir(cfg.Profile()))
	cmd.Env = proc.Environ(env)
	if p.Input != nil {
		cmd.Stdin = bytes.NewReader(p.Input)
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return Ran{}, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		fsx.CloseAll(outR, outW)
		return Ran{}, err
	}
	cmd.Stdout, cmd.Stderr = outW, errW
	terminal.NewSession(cmd)
	proc.HideWindow(cmd)
	err = cmd.Start()
	fsx.CloseAll(outW, errW)
	if err != nil {
		fsx.CloseAll(outR, errR)
		return Ran{Code: -1}, fmt.Errorf("%s could not start: %v.", name, err)
	}
	child := terminal.Watch(cmd)
	child.Own(r.terminal.Supervisor)
	defer child.Release()
	terminal.RegisterChild(cfg, child.Pid(), cmp.Or(p.Purpose, "automation"))
	var stdout, stderr output
	var copies sync.WaitGroup
	copies.Add(2)
	go func() { defer copies.Done(); io.Copy(&stdout, outR) }()
	go func() { defer copies.Done(); io.Copy(&stderr, errR) }()
	done := make(chan struct{})
	go func() {
		copies.Wait()
		child.Wait(0)
		fsx.CloseAll(outR, errR)
		close(done)
	}()
	reap := func() {
		child.KillTree()
		select {
		case <-done:
		case <-time.After(time.Second):
			// Pipes a descendant still holds are let go of
			fsx.CloseAll(outR, errR)
			<-done
		}
	}
	longest := max(p.Limit, time.Second)
	limit := time.NewTimer(longest)
	defer limit.Stop()
	select {
	case <-done:
	case <-limit.C:
		reap()
		return Ran{Out: stdout.text(), Err: stderr.text(), Code: -1},
			fmt.Errorf("%s ran past its limit of %s and was stopped.", name, strs.Span(longest))
	case <-ctx.Done():
		reap()
		return Ran{Out: stdout.text(), Err: stderr.text(), Code: -1}, fmt.Errorf("%s was stopped before it ended: %w.", name, ctx.Err())
	}
	code, _ := child.Poll()
	ran := Ran{Out: stdout.text(), Err: stderr.text(), Code: code}
	// The run it ran for keeps how it exited, which the ledger keeps of the run's attempt
	exitedIn(ctx, code)
	if code != 0 {
		return ran, fmt.Errorf("%s exited with code %d.", name, code)
	}
	return ran, nil
}

// What a program writes on one of its outputs: its first bytes up to the most that is kept, the rest read and let go, so a program that
// writes without end never fills the memory and never waits on a pipe nobody reads
type output struct {
	kept []byte
	over bool
}

func (o *output) Write(data []byte) (int, error) {
	if room := maxOutput - len(o.kept); len(data) > room {
		o.kept, o.over = append(o.kept, data[:max(room, 0)]...), true
	} else {
		o.kept = append(o.kept, data...)
	}
	return len(data), nil
}

// The output as valid text, trimmed, a character the cut split at its end left out and a note of the cut after it when there was more
func (o *output) text() string {
	data := o.kept
	if o.over {
		for i := len(data) - 1; i >= 0 && i >= len(data)-utf8.UTFMax; i-- {
			if utf8.RuneStart(data[i]) {
				if !utf8.FullRune(data[i:]) {
					data = data[:i]
				}
				break
			}
		}
	}
	text := strings.TrimSpace(strings.ToValidUTF8(string(data), "�"))
	if o.over {
		text += "\n... [output cut]"
	}
	return text
}
