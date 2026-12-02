package prompt

import (
	"bytes"
	"context"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nickheyer/icebath/v2/internal/packages"
	agentconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/nickheyer/icebath/v2/internal/prompt"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

const (
	// Longest the first prompt waits for the probe, and those after a probe that ran late
	probeWait     = 10 * time.Second
	probeLateWait = 50 * time.Millisecond
	probeCommand  = 3 * time.Second
)

// Lines on the Python toolchain of the environments the commands of sessions run in, one probe for each set of the variables that decide
// which Python, pip and uv answer there
type probes struct {
	// Host whose environment of a session's commands is probed
	terminal *terminal.Terminal

	mu sync.Mutex
	by map[string]*probe
}

func newProbes(host *terminal.Terminal) *probes {
	return &probes{terminal: host, by: map[string]*probe{}}
}

// The toolchain line of the session's commands when the environment probe is on, empty when the toolchain is in order or the probe is
// still running
func (p *probes) line(ctx context.Context, env *prompt.Env) string {
	if !env.Config.GetBool(agentconfig.EnvironmentProbe) {
		return ""
	}
	vars := p.terminal.SessionEnv(env.Config, env.SessionID)
	key := toolchainKey(vars)
	p.mu.Lock()
	one := p.by[key]
	if one == nil {
		one = new(probe)
		p.by[key] = one
	}
	p.mu.Unlock()
	return one.line(ctx, env, vars)
}

// Prefixes of the variables that change which Python, pip and uv a command finds and how they behave
var toolchainPrefixes = []string{"PYTHON", "PIP_", "UV_", "CONDA", "VIRTUAL_ENV", "PYENV", "HOME"}

// What of the environment decides the toolchain line: its PATH and the variables that steer Python and its package managers
func toolchainKey(vars map[string]string) string {
	var names []string
	for name := range vars {
		if strings.EqualFold(name, "PATH") || slices.ContainsFunc(toolchainPrefixes, func(prefix string) bool {
			return strings.HasPrefix(strings.ToUpper(name), prefix)
		}) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var key strings.Builder
	for _, name := range names {
		key.WriteString(name + "=" + vars[name] + "\x00")
	}
	return key.String()
}

// One line on the Python toolchain of an environment when something about it is worth knowing: probed once, in the background, the first
// time a prompt asks for it
type probe struct {
	mu      sync.Mutex
	started bool
	late    bool
	done    chan struct{}
	text    string
}

// The toolchain line, empty when the toolchain is in order or the probe is still running
func (p *probe) line(ctx context.Context, env *prompt.Env, vars map[string]string) string {
	p.mu.Lock()
	if !p.started {
		p.started, p.done = true, make(chan struct{})
		go func() {
			text := toolchain(vars)
			p.mu.Lock()
			p.text = text
			p.mu.Unlock()
			close(p.done)
		}()
	}
	done, wait := p.done, probeWait
	if p.late {
		wait = probeLateWait
	}
	p.mu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.text
	case <-timer.C:
		p.mu.Lock()
		first := !p.late
		p.late = true
		p.mu.Unlock()
		if first {
			env.Notify("The check of your Python setup did not finish in time, so the agent starts without it.")
		}
	case <-ctx.Done():
	}
	return ""
}

// Where a program is on the PATH of the environment, empty when it isn't there
func lookup(vars map[string]string, program string) string {
	key, ok := terminal.PathKey(vars)
	if !ok {
		return ""
	}
	return packages.Which(program, vars[key])
}

// Output of a program on the PATH of the environment that exits cleanly in it, false otherwise
func output(vars map[string]string, program string, args ...string) (string, bool) {
	path := lookup(vars, program)
	if path == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeCommand)
	defer cancel()
	var stdout bytes.Buffer
	command := exec.CommandContext(ctx, path, args...)
	command.Env, command.Stdout = proc.Environ(vars), &stdout
	proc.HideWindow(command)
	if command.Run() != nil {
		return "", false
	}
	return strings.TrimSpace(stdout.String()), true
}

func pythonVersion(vars map[string]string, program string) string {
	version, _ := output(vars, program, "-c", "import sys; print('.'.join(map(str, sys.version_info[:3])))")
	return version
}

// What is off about python3, python, pip and uv in the environment: a missing pip, pip bound to another Python, an externally managed
// Python without uv; empty when nothing is
func toolchain(vars map[string]string) string {
	python3, python := pythonVersion(vars, "python3"), pythonVersion(vars, "python")
	pip := false
	externallyManaged := false
	if python3 != "" {
		_, pip = output(vars, "python3", "-m", "pip", "--version")
		managed, _ := output(vars, "python3", "-c", "import os; print('yes' if os.path.exists(os.path.join(os.path.dirname(os.__file__), 'EXTERNALLY-MANAGED')) else 'no')")
		externallyManaged = managed == "yes"
	}
	boundTo := ""
	if version, _ := output(vars, "pip", "--version"); strings.HasSuffix(version, ")") {
		if at := strings.Index(version, "(python "); at >= 0 {
			boundTo = strings.TrimSpace(version[at+len("(python ") : len(version)-1])
		}
	}
	uv := lookup(vars, "uv") != ""
	mismatch := boundTo != "" && python3 != "" && !strings.HasPrefix(python3, boundTo)
	if python3 != "" && pip && !mismatch && (!externallyManaged || uv) {
		return ""
	}
	var bits []string
	switch {
	case python3 == "":
		bits = append(bits, "python3=missing")
	case !pip:
		bits = append(bits, "python3="+python3+" (no pip module)")
	default:
		bits = append(bits, "python3="+python3)
	}
	switch {
	case python != "" && python != python3:
		bits = append(bits, "python="+python)
	case python == "" && python3 != "":
		bits = append(bits, "python=missing (use python3)")
	}
	switch {
	case boundTo != "" && mismatch:
		bits = append(bits, "pip→python"+boundTo+" (mismatch)")
	case boundTo != "" && !pip:
		bits = append(bits, "pip→python"+boundTo)
	case boundTo == "" && !pip:
		bits = append(bits, "pip=missing")
	}
	if externallyManaged {
		bits = append(bits, "PEP 668=yes (use venv or uv)")
	}
	if uv {
		bits = append(bits, "uv=installed")
	}
	return "Python toolchain: " + strings.Join(bits, ", ") + "."
}
