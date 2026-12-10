package terminal

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// How long a systemd-run scope probe result is cached.
	scopeProbeTTL = 60 * time.Second
	// scopeMemoryMin caps the probe scope's memory.
	scopeMemoryMin = 64 << 20
)

// scopes tracks whether background commands run in transient systemd user scopes.
type scopes struct {
	mu        sync.Mutex
	available *bool
	probed    time.Time
	// Whether systemd-run supports --expand-environment to prevent $ expansion.
	expand bool
}

func newScopes() *scopes {
	return &scopes{expand: true}
}

// scoped reports whether background commands should run in their own systemd scope so service restarts do not kill them.
func (r *Jobs) scoped(label string) bool {
	if !r.outlive || os.Getenv("INVOCATION_ID") == "" {
		return false
	}
	if r.scopes.ready() {
		return true
	}
	log.Debug().Msg(label + " background executor not isolated in a systemd scope (systemd-run --user unavailable), so the worker shares " +
		"the server's cgroup.")
	return false
}

// ready probes whether systemd-run --user --scope can create a cgroup, caching the result for scopeProbeTTL.
func (s *scopes) ready() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.available != nil && time.Since(s.probed) < scopeProbeTTL {
		return *s.available
	}
	available := false
	if binary, err := exec.LookPath("systemd-run"); err == nil {
		unit := fmt.Sprintf("icebath-probe-scope-%d-%s", os.Getpid(), strs.Random(4))
		for attempt := 0; attempt < 2; attempt++ {
			code, stderr := probeScope(s.argv(binary, unit, scopeMemoryMin, "/bin/sh", "-c", "exit 0"))
			if code != 0 && s.expand && strings.Contains(stderr, "expand-environment") {
				s.expand = false
				continue
			}
			available = code == 0
			if !available {
				log.Debug().Msgf("systemd-run --user --scope probe failed (rc=%d): %s", code, strings.TrimSpace(stderr))
			}
			break
		}
	}
	s.available, s.probed = &available, time.Now()
	return available
}

// probeScope runs a short scope probe and returns its exit code and stderr.
func probeScope(argv []string) (int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = systemdEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok {
			return proc.ExitCode(exit.ProcessState), stderr.String()
		}
		return -1, err.Error()
	}
	return 0, stderr.String()
}

// argv builds the systemd-run command line for a transient scope with memory limits.
func (s *scopes) argv(binary, unit string, memory int64, argv ...string) []string {
	out := []string{binary, "--user", "--scope", "--quiet"}
	if s.expand {
		out = append(out, "--expand-environment=no")
	}
	out = append(out, "--unit", unit, "--collect", "--property", "MemoryAccounting=yes", "--property", fmt.Sprintf("MemoryMax=%d", memory), "--")
	return append(out, argv...)
}

// scope wraps command in a transient systemd scope if enabled, recording the unit name on j.
func (r *Jobs) scope(cfg *config.Config, j *Job, command Command, suffix, label string) Command {
	if !r.scoped(label) {
		return command
	}
	binary, err := exec.LookPath("systemd-run")
	if err != nil {
		return command
	}
	r.scopes.mu.Lock()
	argv := r.scopes.argv(binary, "icebath-worker-"+suffix, scopeMemory(cfg), command.Argv...)
	r.scopes.mu.Unlock()
	j.unit = "icebath-worker-" + suffix + ".scope"
	command.Argv, command.Env = argv, userBus(command.Env)
	return command
}

// scopeMemory returns the scope memory limit in bytes from configuration.
func scopeMemory(cfg *config.Config) int64 {
	return int64(cfg.GetInt(terminalconfig.LocalMemoryMax)) << 20
}

// userBus adds XDG_RUNTIME_DIR and DBUS_SESSION_BUS_ADDRESS so commands reach the user's systemd instance.
func userBus(env []string) []string {
	values := map[string]string{}
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok {
			values[name] = value
		}
	}
	runtime := values["XDG_RUNTIME_DIR"]
	if runtime == "" || !privateDir(runtime) {
		if runtime = fmt.Sprintf("/run/user/%d", os.Getuid()); !privateDir(runtime) {
			return env
		}
	}
	bus := filepath.Join(runtime, "bus")
	if !ownSocket(bus) {
		return env
	}
	values["XDG_RUNTIME_DIR"], values["DBUS_SESSION_BUS_ADDRESS"] = runtime, "unix:path="+bus
	return proc.Environ(values)
}

// systemdEnv returns the minimal host environment needed for systemd-run and systemctl.
func systemdEnv() []string {
	return userBus(proc.Environ(proc.Machine("XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS")))
}

// privateDir reports whether path is an existing directory owned by the current user with no group/other write bits.
func privateDir(path string) bool {
	st, err := os.Lstat(path)
	if err != nil || !filepath.IsAbs(path) || !st.IsDir() {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && int(sys.Uid) == os.Getuid() && st.Mode().Perm()&0o022 == 0
}

// ownSocket reports whether path is a socket owned by the current user.
func ownSocket(path string) bool {
	st, err := os.Lstat(path)
	if err != nil {
		return false
	}
	sys, ok := st.Sys().(*syscall.Stat_t)
	return ok && st.Mode()&os.ModeSocket != 0 && int(sys.Uid) == os.Getuid()
}

// stopUnit stops a transient systemd scope and returns true if stopped or already absent.
func stopUnit(unit string) bool {
	binary, err := exec.LookPath("systemctl")
	if err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--user", "stop", unit)
	cmd.Env = systemdEnv()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err == nil {
		return true
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		text := strings.TrimSpace(stderr.String())
		lower := strings.ToLower(text)
		for _, marker := range []string{"not loaded", "not found", "does not exist"} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
		log.Debug().Msgf("systemctl --user stop %s exited %d: %s", unit, proc.ExitCode(exit.ProcessState), text)
		return false
	}
	log.Debug().Msgf("systemctl --user stop %s failed: %v", unit, err)
	return false
}
