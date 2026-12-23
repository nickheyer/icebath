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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	profileconfig "github.com/lotekrelay/icebath/v2/internal/profile/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/fence"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// maxOutput caps retained stdout/stderr per stream before truncation.
const maxOutput = 64 << 10

// Scripts returns the profile's automation scripts directory. Scripts may not reference paths outside this directory.
func Scripts(cfg *config.Config) string {
	return filepath.Join(cfg.ProfileDir(cfg.Profile()), "scripts")
}

// scriptPath resolves script within the profile's scripts directory and verifies it is a regular file.
func scriptPath(cfg *config.Config, script string) (string, error) {
	dir := Scripts(cfg)
	if strings.ContainsRune(script, 0) {
		return "", errors.New("The script path contains a NUL byte.")
	}
	path := fsx.ExpandHome(strings.TrimSpace(script))
	if path == "" {
		return "", errors.New("No script was specified.")
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	}
	resolved, err := fsx.Real(path)
	if err != nil {
		return "", fmt.Errorf("Script %s not found. Scripts are looked up only in this profile's scripts folder, %s. If the job was copied "+
			"from another profile, copy the script there too, or edit the job to name a script that is there.", script, dir)
	}
	root, err := fsx.Real(dir)
	if err != nil || !fsx.Within(resolved, root) {
		return "", fmt.Errorf("Script %s is outside %s, where scripts must reside.", script, dir)
	}
	if !fsx.IsFile(resolved) {
		return "", fmt.Errorf("Script %s is not a regular file.", script)
	}
	return resolved, nil
}

// Script resolves the command argv to execute script inside the profile's scripts directory using the given or inferred interpreter.
func (r *Runner) Script(cfg *config.Config, script, interpreter string) ([]string, error) {
	// A profile marked as running on another host runs its scripts there; a process started before the mark runs none.
	if refused := profile.RunsElsewhere(cfg); refused != "" {
		return nil, errors.New(refused)
	}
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
			return nil, errors.New("This script requires bash, which is not installed.")
		}
		return []string{bash, path}, nil
	}
	if interpreter = strings.TrimSpace(interpreter); interpreter != "" {
		program := fsx.ExpandHome(interpreter)
		// Resolve relative interpreter paths inside the scripts directory rather than the runner's working directory.
		if strings.ContainsAny(program, `/\`) && !filepath.IsAbs(program) {
			program = filepath.Join(Scripts(cfg), program)
		}
		found := packages.Which(program, env[key])
		if found == "" {
			return nil, fmt.Errorf("Interpreter %s was not found.", interpreter)
		}
		// The lifecycle guard scans a .py script as Python, so running it with anything but Python would run a body the guard never
		// scanned as that language. pythonw discards the output a job reports.
		if strings.ToLower(filepath.Ext(path)) == ".py" && !pythonic(found) {
			return nil, fmt.Errorf("Interpreter %s is not a Python executable, so it cannot run the Python script %s. Name a python, python3 "+
				"or python3.x executable, or remove the interpreter.", interpreter, script)
		}
		return []string{found, path}, nil
	}
	if strings.ToLower(filepath.Ext(path)) == ".py" {
		for _, name := range []string{"python3", "python"} {
			if python := packages.Which(name, env[key]); python != "" {
				return []string{python, path}, nil
			}
		}
		return nil, errors.New("This script requires python3, which is not installed.")
	}
	if fsx.Executable(path) {
		return []string{path}, nil
	}
	return nil, errors.New("Cannot determine how to execute the script. Use a .sh or .py extension, mark it executable, or specify an interpreter.")
}

// pythonImage matches the file name of a console Python executable, such as python, python3 or python3.12.
var pythonImage = lazyRegexp(`^python[0-9]*(\.[0-9]+)*$`)

// pythonic reports whether the executable at path, and the file a link there points to, are console Python executables.
func pythonic(path string) bool {
	names := []string{filepath.Base(path)}
	if resolved, err := fsx.Real(path); err == nil {
		names = append(names, filepath.Base(resolved))
	}
	image := pythonImage()
	for _, name := range names {
		name = strings.TrimSuffix(strings.ToLower(name), ".exe")
		if !image.MatchString(name) {
			return false
		}
	}
	return true
}

// Process configures a subprocess execution for an automation task.
type Process struct {
	// Argv holds the executable and arguments.
	Argv []string
	// Name is the display name used in error messages, defaulting to the executable base name.
	Name string
	// Dir is the working directory, defaulting to the profile directory.
	Dir string
	// Env specifies additional environment variables merged over the profile environment.
	Env map[string]string
	// Input provides optional stdin data.
	Input []byte
	// Limit caps execution duration.
	Limit time.Duration
	// Purpose describes the child process in process listings.
	Purpose string
}

// Ran holds captured output and exit status from an executed Process.
type Ran struct {
	Out, Err string
	Code     int
}

// Exec runs p in its own process group with the profile environment, terminating the process tree on timeout or cancellation.
func (r *Runner) Exec(ctx context.Context, cfg *config.Config, p Process) (Ran, error) {
	if len(p.Argv) == 0 {
		return Ran{}, errors.New("No command was specified.")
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
	// A scheduled script can be one the agent wrote, so it starts under the hold the operating system keeps on the locked skills.
	err = fence.Start(cmd)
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
	// A process bounded by its own limit is the enclosing run's progress, so the run's idle limit does not stop a long script and its
	// ledger heartbeat keeps proving it alive.
	if run := runOf(ctx); run != nil {
		go alive(run, done)
	}
	reap := func() {
		child.KillTree()
		select {
		case <-done:
		case <-time.After(time.Second):
			// Close pipes held open by lingering descendants.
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
			overLimit{fmt.Errorf("%s exceeded its %s limit and was stopped.", name, strs.Span(longest))}
	case <-ctx.Done():
		reap()
		ran := Ran{Out: stdout.text(), Err: stderr.text(), Code: -1}
		// A stopped run names why it stopped, so the script's failure says who stopped it and why rather than a bare cancellation.
		if run := runOf(ctx); run != nil {
			if why := run.Why(); why != "" {
				return ran, fmt.Errorf("%s was stopped before finishing: %s", name, strs.Full(why))
			}
		}
		return ran, fmt.Errorf("%s was canceled before finishing: %w.", name, ctx.Err())
	}
	code, _ := child.Poll()
	ran := Ran{Out: stdout.text(), Err: stderr.text(), Code: code}
	// Record the subprocess exit code on the enclosing run for ledger accounting.
	exitedIn(ctx, code)
	if code != 0 {
		return ran, fmt.Errorf("%s exited with code %d.", name, code)
	}
	return ran, nil
}

// ErrOverLimit matches, with errors.Is, the error of a process Exec stopped because it ran past its own time limit, as opposed to one
// that failed or was stopped with its run.
var ErrOverLimit = errors.New("The process ran past its time limit and was stopped.")

// overLimit wraps the error of a process stopped at its time limit.
type overLimit struct{ error }

func (o overLimit) Unwrap() error { return o.error }

func (overLimit) Is(target error) bool { return target == ErrOverLimit }

// alive touches run on every watch tick until done closes or the run ends.
func alive(run *Run, done <-chan struct{}) {
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-run.ctx.Done():
			return
		case <-tick.C:
			run.Touch()
		}
	}
}

// output captures up to maxOutput bytes of a stream and discards the rest so writers never block.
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

// text returns valid UTF-8 output, trimming any partial rune at the truncation boundary and appending a truncation marker if needed.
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
