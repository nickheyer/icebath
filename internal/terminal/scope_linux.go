package terminal

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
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
	// warned reports, once per process, that background commands run unscoped
	warned sync.Once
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
	r.scopes.warned.Do(func() {
		log.Warn().Msgf("systemd-run --user --scope is unavailable (usually no reachable user D-Bus session at /run/user/%d/bus), so "+
			"background commands share the server's cgroup and stop when it restarts. Run sudo loginctl enable-linger %s and restart the "+
			"server.", os.Getuid(), cmp.Or(os.Getenv("USER"), os.Getenv("LOGNAME"), strconv.Itoa(os.Getuid())))
	})
	return false
}

// lostBus is told about a scoped spawn whose systemd-run ended before the command in it started. When the user bus is gone, which
// deriving it again from the spawn's runtime folder shows, the cached verdict turns false at once: the next spawn runs unscoped, with
// the warning, instead of failing on the same dead bus until the cached verdict expires. runtime is the XDG_RUNTIME_DIR the spawn's
// environment named before the bus was derived, empty when it named none.
func (s *scopes) lostBus(runtime string) {
	var env []string
	if runtime != "" {
		env = []string{"XDG_RUNTIME_DIR=" + runtime}
	}
	for _, entry := range userBus(env) {
		if strings.HasPrefix(entry, "DBUS_SESSION_BUS_ADDRESS=") {
			return
		}
	}
	s.mu.Lock()
	off := false
	s.available, s.probed = &off, time.Now()
	s.mu.Unlock()
	log.Warn().Msg("The user D-Bus session that background command scopes need is gone, so the next background commands run unscoped")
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
	argv := r.scopes.argv(binary, workerPrefix+suffix, scopeMemory(cfg), command.Argv...)
	r.scopes.mu.Unlock()
	j.unit = workerPrefix + suffix + ".scope"
	j.bus = ""
	for _, entry := range command.Env {
		if runtime, ok := strings.CutPrefix(entry, "XDG_RUNTIME_DIR="); ok {
			j.bus = runtime
		}
	}
	command.Argv, command.Env = argv, userBus(command.Env)
	return command
}

// scopeMemory returns the memory cap of a background command's scope in bytes: the most the server's own limits allow, its cgroup's
// memory limit and half of this machine's memory within 4 GiB, tightened by the setting, which never widens it.
func scopeMemory(cfg *config.Config) int64 {
	bound := terminalconfig.MemoryBound()
	if set := int64(cfg.GetInt(terminalconfig.LocalMemoryMax)) << 20; set >= scopeMemoryMin {
		bound = min(bound, set)
	}
	return bound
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

// workerPrefix is the systemd transient scope prefix used for background commands.
const workerPrefix = "icebath-worker-"

// Scoped reports whether pid runs inside an icebath-created systemd scope (foreground or background, current or previous run)
// or still belongs to a session started by this process. Because scopes outlive restarting, background commands remain distinguishable
// from unrelated user programs.
func (t *Terminal) Scoped(pid int) bool {
	if inLed(pid) {
		return true
	}
	for _, group := range proc.Cgroups(pid) {
		for _, unit := range strings.Split(group, "/") {
			if strings.HasSuffix(unit, ".scope") && (strings.HasPrefix(unit, workerPrefix) || strings.HasPrefix(unit, foregroundPrefix)) {
				return true
			}
		}
	}
	return false
}

// foregroundPrefix names the transient scopes foreground commands run in. The icebath process id follows it, so processes sharing one
// user manager never stop each other's commands and a dead process's scopes can be found.
const foregroundPrefix = "icebath-fg"

// foregroundScopes tracks foreground scope use for the process: whether degraded isolation was reported, whether any scope was
// issued, which gates the stop at exit, and whether the scopes of exited processes were swept (sweepScopes).
type foregroundScopes struct {
	warned sync.Once
	issued bool
	mu     sync.Mutex
	swept  sync.Once
}

// sweepScopes starts sweepForegroundScopes once per process, beside the caller and under the host's context, which Close cancels and
// waits for. It runs at the first moment this process is about to run something through the host: it serves (Outlive), creates a
// command environment (open), builds the environment of a child process (childEnv) or starts a child (RunChild). Only a server that
// runs as a systemd service issues foreground scopes, and a scope a crashed one left keeps the processes in it running until a sweep
// stops it, so every process that runs commands or serves sweeps, while a command that runs nothing, such as --help or a shell
// completion, never asks systemd anything.
func (t *Terminal) sweepScopes() {
	t.fg.swept.Do(func() {
		if t.ctx.Err() != nil {
			return
		}
		t.teardown.Go(func() { t.sweepForegroundScopes(t.ctx) })
	})
}

// ForegroundScope wraps cmd in a transient systemd user scope when icebath runs as a systemd service, so a memory-heavy foreground
// command cannot push the service's own cgroup past its limit and take the server down with it. It returns the unit name, or "" when
// cmd runs unwrapped; every fallback leaves the command as it was and is reported once.
func (t *Terminal) ForegroundScope(cmd *exec.Cmd) string {
	if !t.Jobs.outlive || os.Getenv("INVOCATION_ID") == "" {
		return ""
	}
	degraded := func(detail string) {
		t.fg.warned.Do(func() {
			log.Warn().Msg(detail + ", so foreground commands share the service's cgroup and a memory-heavy one can take the server down " +
				"with it. Give this user a session bus (loginctl enable-linger) or install systemd-run.")
		})
	}
	binary, err := exec.LookPath("systemd-run")
	if err != nil || !t.Jobs.scopes.ready() {
		degraded("systemd-run --user --scope is unavailable")
		return ""
	}
	env := cmd.Env
	if env == nil {
		// A command with no environment of its own still never inherits the service-manager and pane variables.
		env = ownEnviron()
	}
	own := ""
	var bare []string
	for _, entry := range env {
		if value, ok := strings.CutPrefix(entry, "DBUS_SESSION_BUS_ADDRESS="); ok {
			own = value
			continue
		}
		bare = append(bare, entry)
	}
	scoped := userBus(bare)
	bus := ""
	for _, entry := range scoped {
		if value, ok := strings.CutPrefix(entry, "DBUS_SESSION_BUS_ADDRESS="); ok {
			bus = value
		}
	}
	if bus == "" {
		degraded("The user D-Bus session is gone")
		return ""
	}
	inner := cmd.Args
	// systemd-run needs the user bus, while the command keeps the bus its environment chose.
	if own != "" && own != bus {
		inner = append([]string{"env", "DBUS_SESSION_BUS_ADDRESS=" + own}, inner...)
	}
	unit := fmt.Sprintf("%s-%d-%s", foregroundPrefix, os.Getpid(), strs.Random(4))
	t.Jobs.scopes.mu.Lock()
	argv := []string{binary, "--user", "--scope", "--quiet"}
	if t.Jobs.scopes.expand {
		argv = append(argv, "--expand-environment=no")
	}
	t.Jobs.scopes.mu.Unlock()
	argv = append(append(argv, "--unit", unit, "--collect", "--"), inner...)
	cmd.Path, cmd.Args, cmd.Env = binary, argv, scoped
	t.fg.mu.Lock()
	t.fg.issued = true
	t.fg.mu.Unlock()
	return unit + ".scope"
}

// stopForegroundScopes enqueues a stop of this process's foreground scopes at exit, once any was issued, so a daemonized descendant a
// finished command left behind dies with icebath. The stop is not awaited, so an escapee ignoring SIGTERM cannot hold shutdown.
func (t *Terminal) stopForegroundScopes() {
	t.fg.mu.Lock()
	issued := t.fg.issued
	t.fg.mu.Unlock()
	if issued {
		stopUnitAsync(fmt.Sprintf("%s-%d-*.scope", foregroundPrefix, os.Getpid()), "")
	}
}

// sweepForegroundScopes stops every loaded foreground scope whose icebath process is gone, the cleanup a crashed process could not do.
// The process id in each unit name says exactly which process issued it, so a live process keeps its scopes.
func (t *Terminal) sweepForegroundScopes(ctx context.Context) {
	binary, err := exec.LookPath("systemctl")
	if err != nil || os.Getenv("INVOCATION_ID") == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--user", "list-units", "--type=scope", "--all", "--plain", "--no-legend", "--no-pager",
		foregroundPrefix+"-*.scope")
	cmd.Env = systemdEnv()
	out, err := cmd.Output()
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		unit := fields[0]
		head, _, _ := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(unit, foregroundPrefix+"-"), ".scope"), "-")
		pid, err := strconv.Atoi(head)
		if err != nil || !strings.HasPrefix(unit, foregroundPrefix+"-") || Alive(pid) {
			continue
		}
		stopUnitAsync(unit, "")
	}
}

// stopUnitAsync enqueues a stop of unit (a glob is allowed) without waiting for it, or sends signal to the unit's processes when signal
// is set.
func stopUnitAsync(unit, signal string) {
	binary, err := exec.LookPath("systemctl")
	if err != nil {
		return
	}
	args := []string{"--user", "--no-block", "stop", unit}
	if signal != "" {
		args = []string{"--user", "--no-block", "kill", "--signal=" + signal, unit}
	}
	cmd := exec.Command(binary, args...)
	cmd.Env = systemdEnv()
	if err := cmd.Start(); err != nil {
		return
	}
	go cmd.Wait()
}
