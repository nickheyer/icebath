package terminal

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// instance runs bash commands inside a named Apptainer or Singularity instance.
type instance struct {
	terminal.HostProcs
	r     *registrant
	spec  *terminal.Spec
	shell *terminal.Shell
	exe   string
	// Environment variables for the profile.
	env   map[string]string
	image string
	id    string
	// When true, writes go to a persistent overlay directory until icebath exits; otherwise they use an ephemeral tmpfs.
	persistent bool
	overlay    string
	cpu        float64
	memory     int
	// Read-only bind mount flags for mounted files and directories.
	binds   []string
	started atomic.Bool
	kills   terminal.RemoteKills
}

// environment wraps a shell backed by a Singularity or Apptainer instance.
type environment struct {
	*terminal.Shell
	box *instance
}

// create starts a hardened container instance with overlay, binds, and resource limits, then initializes the shell.
func (r *registrant) create(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
	cfg := spec.Config
	r.checkUsage(cfg)
	resources, err := terminal.SandboxResources(cfg)
	if err != nil {
		return nil, err
	}
	found, err := r.available(ctx, cfg)
	if err != nil {
		return nil, err
	}
	used, shown := images(cfg)
	image, err := r.sif(ctx, cfg, used, shown, found, func(string) {})
	if err != nil {
		return nil, err
	}
	i := &instance{r: r, spec: spec, exe: found.exe, env: found.env, image: image, id: "icebath_" + strs.Random(6),
		persistent: resources.Persistent, cpu: resources.CPU, memory: resources.Memory}
	scratch, scratchErr := scratchDir(cfg)
	if scratchErr == nil {
		r.remember(scratch)
	} else {
		log.Debug().Err(scratchErr).Msg("Singularity scratch directory unavailable for the exit sweep")
	}
	if i.persistent {
		if scratchErr != nil {
			return nil, scratchErr
		}
		i.overlay = filepath.Join(scratch, "icebath-overlays", "overlay-"+terminal.SafeName(terminal.Task(cfg, name, spec.Key)))
		if err := os.MkdirAll(i.overlay, 0o755); err != nil {
			return nil, err
		}
	}
	needs, _ := spec.Skills(r.skills)
	files, folders := terminal.Handed(cfg, home, needs)
	// A bind mount follows symlinks, so skill folders holding one are mounted from a symlink-free copy.
	folders = spec.Terminal.SafeSkills(folders)
	for _, m := range slices.Concat(files, folders) {
		i.binds = append(i.binds, "--bind", m.Host+":"+m.Sandbox+":ro")
	}
	if err := i.start(ctx); err != nil {
		return nil, err
	}
	i.shell = terminal.NewShell(spec, i, terminal.ShellOptions{
		Backend:    name,
		Cwd:        spec.Cwd,
		Timeout:    spec.Timeout,
		Persist:    true,
		SudoProbe:  true,
		Persistent: i.persistent,
		Forwarded:  i.names,
	})
	i.shell.Init(ctx)
	return &environment{Shell: i.shell, box: i}, nil
}

// start launches the isolated instance without host home access, configuring its overlay or tmpfs, binds, and resource limits.
func (i *instance) start(ctx context.Context) error {
	argv := []string{i.exe, "instance", "start", "--containall", "--no-home"}
	if i.persistent && i.overlay != "" {
		argv = append(argv, "--overlay", i.overlay)
	} else {
		argv = append(argv, "--writable-tmpfs")
	}
	argv = append(argv, i.binds...)
	if i.memory > 0 {
		argv = append(argv, "--memory", strconv.Itoa(i.memory)+"M")
	}
	if i.cpu > 0 {
		argv = append(argv, "--cpus", strconv.FormatFloat(i.cpu, 'f', -1, 64))
	}
	argv = append(argv, i.image, i.id)
	captured, err := terminal.Capture(ctx, argv, 120*time.Second, proc.Environ(i.env))
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		return errors.New("Instance start timed out")
	case err != nil:
		return err
	case captured.Code != 0:
		return fmt.Errorf("Failed to start instance: %s", captured.Stderr)
	}
	i.started.Store(true)
	log.Info().Msgf("Singularity instance %s started (persistent=%t)", i.id, i.persistent)
	return nil
}

// forwarded returns environment variables passed to each command from profile settings and active skills, plus variable names to unset.
func (i *instance) forwarded() (map[string]string, []string) {
	_, values := i.spec.Skills(i.r.skills)
	return i.spec.Terminal.Forward(i.spec.Config, values)
}

// names returns forwarded and unset variable names to exclude from the shell snapshot.
func (i *instance) names() []string {
	values, unset := i.forwarded()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// envPrefix returns the environment variable prefix used to pass variables into the clean container environment.
func (i *instance) envPrefix() string {
	if strings.Contains(strings.ToLower(filepath.Base(i.exe)), "singularity") {
		return "SINGULARITYENV_"
	}
	return "APPTAINERENV_"
}

// prefix returns the exec command arguments to run inside the instance from root with a clean environment.
func (i *instance) prefix() []string {
	return []string{i.exe, "exec", "--cleanenv", "--pwd", "/", "instance://" + i.id}
}

// Run executes bash inside the instance with forwarded variables injected via the container env prefix.
func (i *instance) Run(_ context.Context, script string, login bool, _ time.Duration, stdin *string) (terminal.Proc, error) {
	if !i.started.Load() {
		return nil, errors.New("Singularity instance not started")
	}
	values, unset := i.forwarded()
	argv := append(i.prefix(), "bash")
	if login {
		argv = append(argv, "-l")
	}
	temp := "/tmp"
	if i.shell != nil && i.shell.TempDir() != "" {
		temp = i.shell.TempDir()
	}
	pidfile := terminal.ExecPidfile(temp)
	argv = append(argv, "-c", terminal.RecordExecGroup(terminal.Unset(script, unset), pidfile))
	cmd := exec.Command(argv[0], argv[1:]...)
	env := maps.Clone(i.env)
	for name, value := range values {
		env[i.envPrefix()+name] = value
	}
	cmd.Env = proc.Environ(env)
	terminal.NewSession(cmd)
	p, err := terminal.Carry(cmd, stdin)
	if err != nil {
		return nil, err
	}
	p.Recorded(pidfile)
	p.Own(i.spec.Terminal.Supervisor)
	return p, nil
}

// Kill stops the command's process group inside the instance, then terminates the host exec client.
func (i *instance) Kill(p terminal.Proc) {
	i.killInside(p)
	i.HostProcs.Kill(p)
}

// ForceKill stops the command's process group inside the instance and force-kills the host exec client.
func (i *instance) ForceKill(p terminal.Proc) {
	i.killInside(p)
	i.HostProcs.ForceKill(p)
}

// killInside asynchronously kills the command's recorded process group inside the instance.
func (i *instance) killInside(p terminal.Proc) {
	host, ok := p.(*terminal.HostProc)
	if !ok || host.Pidfile() == "" || !i.started.Load() {
		return
	}
	argv := append(i.prefix(), "bash", "-c", terminal.ExecGroupKill(host.Pidfile()))
	i.kills.Add(terminal.LaunchRemoteKill(argv, proc.Environ(i.env), terminal.RemoteKillTimeout, "singularity-exec-kill"))
}

// Cleanup waits for in-flight remote kills and stops the instance. Persistent overlays remain until icebath exits.
func (i *instance) Cleanup(bool) error {
	if !i.started.Load() {
		return nil
	}
	i.kills.Wait(terminal.RemoteKillTimeout)
	argv := []string{i.exe, "instance", "stop", i.id}
	_, err := terminal.Capture(context.Background(), argv, 30*time.Second, proc.Environ(i.env))
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		log.Warn().Msgf("Failed to stop Singularity instance %s: Command '%s' timed out after 30 seconds", i.id, strs.Quote(argv...))
	case err != nil:
		log.Warn().Msgf("Failed to stop Singularity instance %s: %s", i.id, err)
	default:
		log.Info().Msgf("Singularity instance %s stopped", i.id)
	}
	i.started.Store(false)
	return nil
}

// ExecPrefix returns the exec arguments for the instance, or nil if it has not started. Instances always run as the invoking user.
func (e *environment) ExecPrefix(string, bool) ([]string, error) {
	if !e.box.started.Load() {
		return nil, nil
	}
	return e.box.prefix(), nil
}

// ExecEnv returns a copy of the profile environment used by ExecPrefix.
func (e *environment) ExecEnv() map[string]string {
	return maps.Clone(e.box.env)
}
