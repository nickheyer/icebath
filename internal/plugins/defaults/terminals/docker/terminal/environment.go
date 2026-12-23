package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Output substrings indicating a container was removed externally.
var goneMarkers = []string{"No such container", "is not running", "no such container"}

// container manages a Docker container and its interactive bash session.
type container struct {
	terminal.HostProcs
	r     *registrant
	spec  *terminal.Spec
	shell *terminal.Shell
	// Container runtime configured for the profile.
	docker engine
	o      *options
	// Base docker run flags excluding security flags.
	args []string
	// Run container with the host user's UID and GID.
	asUser bool
	// Mount and tmpfs flags used in container fingerprint matching.
	fixed []string
	// Environment variables applied at docker run.
	runEnv map[string]string
	// Environment variables and unset names captured for login shells.
	initEnv   map[string]string
	initUnset []string
	// Persistent host directories bound at /root and /workspace.
	binds []bind
	// Host working directory and its container mount point.
	hostCwd, mount string
	// Egress proxy label hash stored for container matching.
	egress string
	// Internal proxy-only network name when Required proxy mode is active, or "".
	proxyNetwork string

	mu    sync.Mutex
	id    string
	image string
	// Unexpanded image name used in logs and error messages.
	shown string
	// True when the image entrypoint is s6-overlay init.
	s6     bool
	labels map[string]string
	// Signals background cleanup completion.
	cleanup chan struct{}
	// Serializes container recreation.
	recovering sync.Mutex
}

// environment wraps a terminal shell backed by a Docker container.
type environment struct {
	*terminal.Shell
	box *container
}

// create starts or attaches to a Docker container and initializes its shell.
func (r *registrant) create(ctx context.Context, spec *terminal.Spec) (terminal.Environment, error) {
	cfg := spec.Config
	o, err := readOptions(cfg, terminal.Task(cfg, name, spec.Key))
	if err != nil {
		return nil, err
	}
	docker, err := r.available(ctx, cfg)
	if err != nil {
		return nil, err
	}
	r.reap(ctx, cfg, docker, o.shared)
	cwd := spec.Cwd
	if cwd == "~" || cwd == "" {
		cwd = "/root"
	}
	log.Info().Str("volumes", listOf(o.said.All(o.volumes))).Msg("DockerEnvironment volumes")
	c := &container{r: r, spec: spec, docker: docker, o: o, image: o.image, shown: o.said.Say(o.image)}
	proxyState := spec.Terminal.Proxy(cfg)
	active, err := proxyReady(proxyState)
	if err != nil {
		return nil, err
	}
	var target egressTarget
	reachable := true
	switch {
	case active && proxyState.Enforce && o.network:
		target, err = r.prepareEgress(ctx, docker, o, proxyState)
		if err != nil {
			return nil, err
		}
		o.proxyOnly = true
	case active:
		target, reachable = r.hostTarget(ctx, docker, proxyState, o.network)
	}
	proxy, err := egressOf(proxyState, target)
	if err != nil {
		return nil, err
	}
	if !reachable {
		proxy = egress{}
	}
	if len(proxy.overrides) > 0 {
		if err := proxy.checkForward(o.forward, o.said); err != nil {
			return nil, err
		}
		if err := proxy.checkEnv(o.env); err != nil {
			return nil, err
		}
		if err := proxy.checkExtra(o.extra, o.said); err != nil {
			return nil, err
		}
	}
	resources, err := r.resourceArgs(ctx, docker, o)
	if err != nil {
		return nil, err
	}
	volumes, writable, err := c.mounts()
	if err != nil {
		return nil, err
	}
	if c.mount != "" && followsMount(cwd, c.mount) {
		log.Info().Str("mount", c.mount).Str("requested", o.said.Say(cwd)).Msg("Container cwd follows configured host workspace")
		cwd = c.mount
	}
	needs, _ := spec.Skills(r.skills)
	files, folders := terminal.Handed(cfg, terminal.SandboxProfile, needs)
	// A bind mount follows symlinks, so skill folders holding one are mounted from a symlink-free copy.
	folders = spec.Terminal.SafeSkills(folders)
	volumes = append(volumes, readonly(files, folders, o.said)...)
	c.runEnv, c.egress, c.proxyNetwork = proxy.merge(o.env), proxy.label(), proxy.network
	volumes = append(volumes, proxy.volumes...)
	user := hostUserArgs(o.asUser)
	log.Info().Str("args", listOf(o.said.All(volumes))).Msg("Docker volume_args")
	c.args = slices.Concat(user, writable, resources, proxy.hosts, volumes, nameOnly(c.runEnv), o.extra)
	c.asUser, c.fixed = len(user) > 0, slices.Concat(writable, volumes)
	if err := c.start(ctx, cwd); err != nil {
		return nil, err
	}
	values, unset := c.forwarded()
	c.initEnv = maps.Clone(o.env)
	maps.Copy(c.initEnv, values)
	for _, name := range unset {
		delete(c.initEnv, name)
	}
	c.initUnset = unset
	c.shell = terminal.NewShell(spec, c, terminal.ShellOptions{
		Backend:       name,
		Cwd:           cwd,
		Timeout:       spec.Timeout,
		Persist:       true,
		SudoProbe:     true,
		Persistent:    o.persistent,
		SessionScoped: o.sessionScoped,
		HostCwd:       c.hostCwd,
		Mount:         c.mount,
		Forwarded:     c.names,
	})
	c.shell.Init(ctx)
	return &environment{Shell: c.shell, box: c}, nil
}

// start ensures the sandbox image exists, reuses or creates the container, and reclaims host-owned files.
func (c *container) start(ctx context.Context, cwd string) error {
	cfg := c.spec.Config
	c.mu.Lock()
	image, shown := c.image, c.shown
	c.mu.Unlock()
	if err := sandbox.Ensure(ctx, c.docker.program, c.docker.env, image, buildLog); err != nil {
		return err
	}
	s6 := initEntrypoint(ctx, c.docker, image)
	if s6 {
		log.Info().Str("image", shown).
			Msg("Docker: image uses /init (s6-overlay) as entrypoint; omitting --init and mounting /run with exec")
	}
	if c.o.snap {
		log.Warn().Msg(dockerconfig.SnapCompat + ": running without --init and no-new-privileges (snap Docker under AppArmor)")
	}
	labels := map[string]string{agentLabel: "1", taskLabel: label(c.o.task), profileLabel: identity(cfg, c.o.shared), egressLabel: c.egress}
	if m := workspaceTask().FindStringSubmatch(c.o.task); m != nil {
		labels[workspaceLabel] = m[1]
	}
	if c.o.shared == "" {
		labels[environmentLabel] = fingerprint(cfg, image, c.fixed)
	}
	c.mu.Lock()
	c.s6, c.labels = s6, labels
	c.mu.Unlock()
	log.Info().Str("args", listOf(c.told(c.runArgs()))).Msg("Docker run_args")
	if c.o.reuse && c.attach(ctx) {
		c.r.stripPrivileges(ctx, cfg, c.docker, c.current(), nil)
	} else {
		id, err := c.run(ctx, cwd)
		if err != nil {
			return err
		}
		c.set(id)
	}
	reclaim(ctx, c.docker, c.current(), c.binds)
	return nil
}

// buildLog logs image build progress lines.
func buildLog(line string, headline bool) {
	if headline {
		log.Info().Msg(line)
		return
	}
	log.Debug().Msg(line)
}

// runArgs prepends security flags to the container's base docker run arguments.
func (c *container) runArgs() []string {
	c.mu.Lock()
	s6 := c.s6
	c.mu.Unlock()
	return append(securityArgs(c.asUser, s6, c.o.snap), c.args...)
}

// told formats command arguments using unexpanded config expressions where available.
func (c *container) told(words []string) []string {
	c.mu.Lock()
	image, shown := c.image, c.shown
	c.mu.Unlock()
	out := make([]string, len(words))
	for i, word := range words {
		switch word {
		case c.docker.program:
			out[i] = cmp.Or(c.docker.shown, word)
		case image:
			out[i] = shown
		default:
			out[i] = c.o.said.Say(word)
		}
	}
	return out
}

// mounts configures user volumes, host working directory mounts, and persistent or tmpfs sandbox directories.
func (c *container) mounts() (volumes, writable []string, err error) {
	volumes = volumeArgs(c.o.volumes, c.o.said)
	explicit := workspaceTaken(volumes)
	target, existing := "", false
	if host := c.spec.HostCwd; host != "" {
		if !fsx.IsDir(host) {
			log.Debug().Str("host_cwd", host).Msg("Skipping docker cwd mount: host_cwd is not a valid directory")
		} else {
			target, existing = bindTarget(volumes, host)
			c.hostCwd, c.mount = host, target
		}
	}
	bound := target != "" && !existing
	workspace := !(bound && target == "/workspace") && !explicit
	if c.o.persistent {
		dir, err := terminal.SandboxDir(c.spec.Config)
		if err != nil {
			return nil, nil, err
		}
		folder := filepath.Join(dir, "docker", terminal.SafeName(c.o.task))
		home := filepath.Join(folder, "home")
		if err := os.MkdirAll(home, 0o755); err != nil {
			return nil, nil, err
		}
		c.binds = []bind{{home, "/root"}}
		if workspace {
			path := filepath.Join(folder, "workspace")
			if err := os.MkdirAll(path, 0o755); err != nil {
				return nil, nil, err
			}
			c.binds = append(c.binds, bind{path, "/workspace"})
		}
		for _, b := range c.binds {
			writable = append(writable, "-v", b.host+":"+b.sandbox)
		}
	} else {
		if workspace {
			writable = append(writable, "--tmpfs", "/workspace:rw,exec,size=10g")
		}
		writable = append(writable, "--tmpfs", "/home:rw,exec,size=1g", "--tmpfs", "/root:rw,exec,size=1g")
	}
	switch {
	case bound:
		log.Info().Str("target", target).Str("host", c.o.said.Say(c.hostCwd)).Msg("Mounting configured host cwd")
		volumes = append([]string{"-v", c.hostCwd + ":" + target}, volumes...)
	case explicit && !existing:
		log.Debug().Msg("Skipping docker cwd mount: /workspace already mounted by user config")
	}
	return volumes, writable, nil
}

// readonly builds read-only -v flags for credential files and skill folders, recording unexpanded display forms.
func readonly(files, folders []terminal.Mount, words terminal.Said) []string {
	var args []string
	mount := func(m terminal.Mount, kind, problem string) {
		host, sandbox := m.Told()
		if problem != "" {
			log.Warn().Str("kind", kind).Str("problem", problem).Str("source", host).Msg("Docker: skipping mount")
			return
		}
		spec := m.Host + ":" + m.Sandbox + ":ro"
		words.Add([]string{spec}, []string{host + ":" + sandbox + ":ro"})
		args = append(args, "-v", spec)
		log.Info().Str("kind", kind).Str("host", host).Str("container", sandbox).Msg("Docker: mounting")
	}
	for _, m := range files {
		problem := ""
		switch {
		case fsx.IsDir(m.Host):
			problem = "source is a directory (likely Docker-in-Docker auto-creation)"
		case !fsx.IsFile(m.Host):
			problem = "source not found"
		}
		mount(m, "credential", problem)
	}
	for _, m := range folders {
		problem := ""
		if !fsx.IsDir(m.Host) {
			problem = "source is not a directory"
		}
		mount(m, "folder", problem)
	}
	return args
}

func (c *container) current() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.id
}

func (c *container) set(id string) {
	c.mu.Lock()
	c.id = id
	c.mu.Unlock()
}

// take clears and returns the current container ID.
func (c *container) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.id
	c.id = ""
	return id
}

// filters returns docker ps label filters for matching containers.
func (c *container) filters() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	filters := []string{"--filter", "label=" + agentLabel + "=1"}
	for _, key := range []string{taskLabel, profileLabel, egressLabel, environmentLabel} {
		if value := c.labels[key]; value != "" {
			filters = append(filters, "--filter", "label="+key+"="+value)
		}
	}
	return filters
}

// find searches for an existing container matching the current labels, preferring running ones.
func (c *container) find(ctx context.Context) (string, string, bool) {
	args := append(append([]string{"ps", "-a"}, c.filters()...), "--format", "{{.ID}}\t{{.State}}")
	captured := c.docker.query(ctx, 10*time.Second, "docker ps probe failed; starting a fresh container",
		"docker ps probe returned nonzero; starting a fresh container", args...)
	if captured == nil {
		return "", "", false
	}
	var first, firstState string
	for _, line := range strings.Split(captured.Stdout, "\n") {
		id, state, ok := strings.Cut(line, "\t")
		if !ok || strings.TrimSpace(id) == "" {
			continue
		}
		state = strings.ToLower(strings.TrimSpace(state))
		if state == "running" {
			return id, state, true
		}
		if first == "" {
			first, firstState = id, state
		}
	}
	return first, firstState, first != ""
}

// attach reuses an existing matching container, checking image pinning and network isolation.
func (c *container) attach(ctx context.Context) bool {
	id, state, ok := c.find(ctx)
	if !ok {
		return false
	}
	c.mu.Lock()
	image, shown, task, profile := c.image, c.shown, c.labels[taskLabel], c.labels[profileLabel]
	c.mu.Unlock()
	remove := func(about zerolog.Logger, text string) bool {
		about.Warn().Msg(text)
		if _, err := c.docker.capture(ctx, 30*time.Second, "rm", "-f", id); err != nil {
			log.Warn().Str("container", short(id)).Err(err).Msg("Failed to remove mismatched container")
		}
		return false
	}
	if actual := inspectValue(ctx, c.docker, id, "{{.Config.Image}}", "docker inspect Image"); actual != "" && actual != image {
		about := log.With().Str("container", short(id)).Str("running", actual).Str("configured", shown).Str("task", task).
			Str("profile", profile).Logger()
		switch {
		case !c.o.pinned:
			about.Warn().Msg("Existing container uses a different image because the default Docker image changed. Keeping existing sandbox. " +
				"Set Image in the Docker settings of /sandbox to switch (files in /root and /workspace are preserved), or set it to the " +
				"current image to silence this warning.")
		case !imageReady(ctx, c.docker, image, shown):
			about.Warn().Msg("Existing container uses a different image, and the new image could not be pulled; keeping current sandbox.")
		default:
			return remove(about, "Existing container image differs from configured Image; removing and starting a fresh container.")
		}
	}
	if !c.o.network {
		if mode := inspectValue(ctx, c.docker, id, "{{.HostConfig.NetworkMode}}", "docker inspect NetworkMode"); mode != "none" {
			about := log.With().Str("container", short(id)).Str("mode", cmp.Or(mode, "unknown")).Str("task", task).Str("profile", profile).
				Logger()
			return remove(about, "Existing container has network access while Network is disabled in the Docker settings, so it is removed and a fresh container starts.")
		}
	} else if c.proxyNetwork != "" {
		if mode := inspectValue(ctx, c.docker, id, "{{.HostConfig.NetworkMode}}", "docker inspect NetworkMode"); mode != c.proxyNetwork {
			about := log.With().Str("container", short(id)).Str("mode", cmp.Or(mode, "unknown")).Str("want", c.proxyNetwork).
				Str("task", task).Str("profile", profile).Logger()
			return remove(about, "Existing container is not attached to the proxy-only egress network. Removing it to start a fresh container.")
		}
	}
	if state != "running" {
		if err := c.resume(ctx, id); err != nil {
			log.Warn().Str("container", short(id)).Str("state", state).Err(err).
				Msg("Failed to start existing container; starting a fresh container.")
			return false
		}
	}
	c.set(id)
	log.Info().Str("container", short(id)).Str("task", task).Str("profile", profile).Str("prior_state", state).Msg("Reusing container")
	return true
}

// inspectValue reads a single formatted field from docker inspect.
func inspectValue(ctx context.Context, docker engine, id, format, what string) string {
	captured := docker.query(ctx, 10*time.Second, what+" failed", what+" returned nonzero", "inspect", "--format", format, id)
	if captured == nil {
		return ""
	}
	return strings.TrimSpace(captured.Stdout)
}

// imageReady ensures the configured image is available locally or pulled.
func imageReady(ctx context.Context, docker engine, image, shown string) bool {
	if sandbox.Default(image) {
		if err := sandbox.Ensure(ctx, docker.program, docker.env, image, buildLog); err != nil {
			log.Warn().Str("image", shown).Err(err).Msg("Docker: could not build the sandbox image")
			return false
		}
		return true
	}
	if captured, err := docker.capture(ctx, 30*time.Second, "image", "inspect", image, "--format", "{{.Id}}"); err == nil && captured.Code == 0 {
		return true
	}
	captured, err := docker.capture(ctx, 900*time.Second, "pull", image)
	if err != nil {
		log.Warn().Str("image", shown).Err(err).Msg("Docker: could not pull image")
		return false
	}
	return captured.Code == 0
}

// resume restarts a stopped container.
func (c *container) resume(ctx context.Context, id string) error {
	argv := []string{c.docker.program, "start", id}
	captured, err := c.docker.capture(ctx, 30*time.Second, argv[1:]...)
	if err != nil {
		return err
	}
	return captured.Err(argv)
}

// runCommand builds the full docker run command line.
func (c *container) runCommand(name, workdir string) []string {
	c.mu.Lock()
	s6, image := c.s6, c.image
	labels := maps.Clone(c.labels)
	c.mu.Unlock()
	argv := []string{c.docker.program, "run", "-d"}
	if !s6 && !c.o.snap {
		argv = append(argv, "--init")
	}
	argv = append(argv, "--name", name)
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		argv = append(argv, "--label", key+"="+labels[key])
	}
	argv = append(argv, "-w", workdir)
	argv = append(argv, c.runArgs()...)
	return append(argv, image, "sleep", "infinity")
}

// run starts a new container and cleans up if startup fails.
func (c *container) run(ctx context.Context, cwd string) (string, error) {
	name := "icebath-" + strs.Random(4)
	argv := c.runCommand(name, cwd)
	log.Debug().Str("argv", strs.Quote(c.told(argv)...)).Msg("Starting container")
	captured, err := terminal.Capture(ctx, argv, 120*time.Second, c.docker.environ(c.runEnv))
	if err == nil {
		err = captured.Err(c.told(argv))
	}
	if err != nil {
		log.Warn().Str("name", name).Err(err).Msg("docker run failed, cleaning up orphaned container")
		c.docker.capture(context.Background(), 10*time.Second, "rm", "-f", name)
		return "", err
	}
	id := strings.TrimSpace(captured.Stdout)
	log.Info().Str("name", name).Str("id", short(id)).Msg("Started container")
	return id, nil
}

// forwarded returns environment variables and unset names for each command.
func (c *container) forwarded() (map[string]string, []string) {
	_, values := c.spec.Skills(c.r.skills)
	return c.spec.Terminal.Forward(c.spec.Config, values, c.o.forward...)
}

// names returns forwarded and unset variable names excluded from the shell snapshot.
func (c *container) names() []string {
	values, unset := c.forwarded()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// Run executes bash inside the container via docker exec with profile-scoped environment variables.
func (c *container) Run(_ context.Context, script string, login bool, _ time.Duration, stdin *string) (terminal.Proc, error) {
	id := c.current()
	if id == "" {
		return nil, errors.New("Container not started")
	}
	argv := []string{c.docker.program, "exec"}
	if stdin != nil {
		argv = append(argv, "-i")
	}
	values, unset := c.initEnv, c.initUnset
	if !login {
		values, unset = c.forwarded()
	}
	argv = append(argv, nameOnly(values)...)
	argv = append(argv, id, "bash")
	if login {
		argv = append(argv, "-l")
	}
	pidfile := terminal.ExecPidfile(c.shell.TempDir())
	argv = append(argv, "-c", terminal.RecordExecGroup(terminal.Unset(script, unset), pidfile))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = c.docker.environ(values)
	terminal.NewSession(cmd)
	p, err := terminal.Carry(cmd, stdin)
	if err != nil {
		return nil, err
	}
	p.Recorded(pidfile)
	p.Own(c.spec.Terminal.Supervisor)
	return p, nil
}

// Kill stops the command's process group inside the container, then the host-side client: killing only the docker exec client does
// not signal the process it started, so a timed-out or interrupted command would keep running in the shared container. It never waits
// for the round trip.
func (c *container) Kill(p terminal.Proc) {
	c.killInside(p)
	c.HostProcs.Kill(p)
}

// ForceKill stops the command inside the container and kills the client without grace, since icebath exits next.
func (c *container) ForceKill(p terminal.Proc) {
	c.killInside(p)
	c.HostProcs.ForceKill(p)
}

// killInside launches the kill of a command's recorded process group inside the container.
func (c *container) killInside(p terminal.Proc) {
	host, ok := p.(*terminal.HostProc)
	if !ok || host.Pidfile() == "" {
		return
	}
	if id := c.current(); id != "" {
		argv := []string{c.docker.program, "exec", id, "bash", "-c", terminal.ExecGroupKill(host.Pidfile())}
		terminal.LaunchRemoteKill(argv, c.docker.environ(nil), 10*time.Second, "docker-exec-kill")
	}
}

// background runs cleanup work asynchronously and tracks completion for WaitCleanup.
func (c *container) background(work func()) {
	done := make(chan struct{})
	c.mu.Lock()
	c.cleanup = done
	c.mu.Unlock()
	c.spec.Terminal.Background(func() {
		defer close(done)
		work()
	})
}

// Cleanup strips privileges on reusable containers, or stops, restores host ownership, and removes ephemeral ones.
// Force removes the container regardless of reuse settings.
func (c *container) Cleanup(force bool) error {
	id := c.take()
	if id == "" {
		return nil
	}
	cfg, docker, binds := c.spec.Config, c.docker, slices.Clone(c.binds)
	if !force && c.o.reuse {
		c.background(func() { c.r.stripPrivileges(context.Background(), cfg, docker, id, nil) })
		return nil
	}
	c.background(func() { c.r.remove(context.Background(), cfg, docker, id, binds) })
	return nil
}

// remove stops the container, restores host file ownership, and removes it.
func (r *registrant) remove(ctx context.Context, cfg *config.Config, docker engine, id string, binds []bind) {
	if _, err := docker.capture(ctx, 30*time.Second, "stop", "-t", "10", id); err != nil {
		log.Warn().Str("container", short(id)).Err(err).Msg("docker stop timed out / failed")
	}
	if len(binds) > 0 {
		r.handBack(ctx, cfg, docker, id, binds, nil)
	}
	if _, err := docker.capture(ctx, 30*time.Second, "rm", "-f", id); err != nil {
		log.Warn().Str("container", short(id)).Err(err).Msg("docker rm -f failed")
	}
}

// Execute runs a command, handling pinned image switches and recovering if the container was removed externally.
func (e *environment) Execute(ctx context.Context, command string, opts terminal.Exec) (*terminal.Result, error) {
	if err := e.box.follow(ctx); err != nil {
		return nil, err
	}
	result, err := e.Shell.Execute(ctx, command, opts)
	if err != nil {
		return result, err
	}
	if result.Code != 0 && e.RecoverGone(ctx, result.Output) {
		return e.Shell.Execute(ctx, command, opts)
	}
	return result, nil
}

// RecoverGone recreates a reusable container if it was removed externally.
func (e *environment) RecoverGone(ctx context.Context, output string) bool {
	gone := slices.ContainsFunc(goneMarkers, func(marker string) bool { return strings.Contains(output, marker) })
	return gone && e.box.o.reuse && e.box.recreate(ctx)
}

// recreate finds or creates a replacement container and reinitializes the shell.
func (c *container) recreate(ctx context.Context) bool {
	c.recovering.Lock()
	defer c.recovering.Unlock()
	old := c.take()
	log.Warn().Str("container", short(old)).Msg("Container appears to be gone; recreating")
	if id, state, ok := c.find(ctx); ok {
		if state == "running" {
			c.set(id)
			log.Info().Str("container", short(id)).Msg("Recovery: reusing running container")
		} else if err := c.resume(ctx, id); err == nil {
			c.set(id)
			log.Info().Str("container", short(id)).Msg("Recovery: restarted container")
		} else {
			log.Warn().Str("container", short(id)).Err(err).Msg("Recovery: failed to start container")
		}
	}
	if c.current() == "" {
		name := "icebath-" + strs.Random(4)
		argv := c.runCommand(name, c.shell.Cwd())
		captured, err := terminal.Capture(ctx, argv, 120*time.Second, c.docker.environ(c.runEnv))
		if err == nil {
			err = captured.Err(c.told(argv))
		}
		if err != nil {
			log.Error().Err(err).Msg("Recovery: failed to create new container")
			return false
		}
		c.set(strings.TrimSpace(captured.Stdout))
		log.Info().Str("name", name).Str("container", short(c.current())).Msg("Recovery: created fresh container")
	}
	c.shell.Init(ctx)
	log.Info().Str("container", short(c.current())).Msg("Recovered the sandbox in a new container")
	c.shell.MarkRecreated()
	return true
}

// follow replaces the container when Image changes and pinning is enabled.
func (c *container) follow(ctx context.Context) error {
	cfg := c.spec.Config
	want := strings.TrimSpace(cfg.GetString(dockerconfig.Image))
	// Use the unexpanded image expression in logs and errors.
	told := terminal.Written(cfg, dockerconfig.Image)
	c.mu.Lock()
	image, shown := c.image, c.shown
	c.mu.Unlock()
	if want == image || !pinned(cfg) {
		return nil
	}
	c.recovering.Lock()
	defer c.recovering.Unlock()
	if c.current() == "" {
		return nil
	}
	log.Info().Str("from", shown).Str("to", told).Msg("Image in the Docker settings changed, so the sandbox is created again")
	c.r.remove(ctx, cfg, c.docker, c.take(), c.binds)
	c.mu.Lock()
	c.image, c.shown = want, told
	c.mu.Unlock()
	if err := c.start(ctx, c.shell.Cwd()); err != nil {
		return fmt.Errorf("moving Docker sandbox to %s: %w", told, err)
	}
	c.shell.Init(ctx)
	c.shell.MarkRecreated()
	return nil
}

// StopIdle stops idle workspace containers for later reuse instead of deleting them.
func (e *environment) StopIdle() error {
	c := e.box
	if !workspaceTask().MatchString(c.o.task) {
		return c.Cleanup(false)
	}
	id := c.take()
	if id == "" {
		return nil
	}
	cfg, docker := c.spec.Config, c.docker
	c.background(func() {
		ctx := context.Background()
		if _, err := docker.capture(ctx, 30*time.Second, "stop", "-t", "10", id); err != nil {
			log.Warn().Str("container", short(id)).Err(err).Msg("docker stop (idle workspace) failed")
		}
		c.r.stripPrivileges(ctx, cfg, docker, id, nil)
	})
	return nil
}

// WaitCleanup waits for any in-flight background cleanup to finish.
func (e *environment) WaitCleanup(timeout time.Duration) {
	e.box.mu.Lock()
	done := e.box.cleanup
	e.box.mu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(timeout):
	}
}

// Box returns the container ID and runtime binary path.
func (e *environment) Box() (string, string) {
	return e.box.current(), e.box.docker.program
}

// ExecEnv returns a copy of the profile's Docker environment map.
func (e *environment) ExecEnv() map[string]string {
	return maps.Clone(e.box.docker.env)
}

// ExecPrefix returns a docker exec prefix for the running container.
func (e *environment) ExecPrefix(user string, interactive bool) ([]string, error) {
	id := e.box.current()
	if id == "" {
		return nil, errors.New("Container not started")
	}
	argv := []string{e.box.docker.program, "exec"}
	if interactive {
		argv = append(argv, "-i")
	}
	if user != "" {
		argv = append(argv, "-u", user)
	}
	return append(argv, id), nil
}
