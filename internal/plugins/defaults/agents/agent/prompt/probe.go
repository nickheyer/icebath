package prompt

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/packages"
	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	// Wait budgets for initial and timed-out Python environment probes.
	probeWait     = 10 * time.Second
	probeLateWait = 50 * time.Millisecond
	probeCommand  = 3 * time.Second
)

// Caches background Python toolchain probes keyed by environment variables.
type probes struct {
	// Terminal host providing session environments to probe.
	terminal *terminal.Terminal

	mu sync.Mutex
	by map[string]*probe
}

func newProbes(host *terminal.Terminal) *probes {
	return &probes{terminal: host, by: map[string]*probe{}}
}

// Returns the Python toolchain note if EnvironmentProbe is enabled and issues are detected, or empty while pending or healthy.
func (p *probes) line(ctx context.Context, env *prompt.Env) string {
	// A hosted profile's commands run in its sandbox, so this machine's toolchain says nothing about it.
	if !env.Config.GetBool(agentconfig.EnvironmentProbe) || hosted(env.Config) {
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

// Environment variable prefixes that affect Python, pip, and uv resolution.
var toolchainPrefixes = []string{"PYTHON", "PIP_", "UV_", "CONDA", "VIRTUAL_ENV", "PYENV", "HOME"}

// Builds a cache key from PATH and Python-related environment variables.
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

// Single background Python toolchain probe run once per unique environment.
type probe struct {
	mu      sync.Mutex
	started bool
	late    bool
	done    chan struct{}
	text    string
}

// Waits up to probeWait (or probeLateWait after a prior timeout) and returns the cached probe result.
func (p *probe) line(ctx context.Context, env *prompt.Env, vars map[string]string) string {
	p.mu.Lock()
	if !p.started {
		p.started, p.done = true, make(chan struct{})
		go func() {
			var text string
			// A panic while probing leaves the line out instead of ending the process, and whoever waits is still released.
			defer func() {
				if failure := recover(); failure != nil {
					log.Error().Str("panic", fmt.Sprint(failure)).Bytes("stack", debug.Stack()).Msg("Recovered a panic while probing the toolchain")
				}
				p.mu.Lock()
				p.text = text
				p.mu.Unlock()
				close(p.done)
			}()
			text = toolchain(vars)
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
			env.Notify("The Python toolchain probe timed out, so the session starts without it.")
		}
	case <-ctx.Done():
	}
	return ""
}

// Resolves program on PATH in vars, returning empty if unavailable.
func lookup(vars map[string]string, program string) string {
	key, ok := terminal.PathKey(vars)
	if !ok {
		return ""
	}
	return packages.Which(program, vars[key])
}

// Runs program with args in vars under probeCommand timeout and returns trimmed stdout.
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

// Inspects python3, python, pip, and uv in vars and returns a diagnostic line if issues are found.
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
