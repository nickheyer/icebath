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

	"github.com/nickheyer/icebath/v2/internal/config"
	dockerconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// What docker says of a container removed behind icebath's back
var goneMarkers = []string{"No such container", "is not running", "no such container"}

// A Docker container and the bash its commands run in, the runner under the environment's shell
type container struct {
	terminal.HostProcs
	r     *registrant
	spec  *terminal.Spec
	shell *terminal.Shell
	// Runtime the container runs on, in the environment of the profile it was made for
	docker engine
	o      *options
	// Flags of docker run that hold whatever the image: user, writable folders, resources, proxy host, mounts, variables, extra flags
	args []string
	// The container runs as the host user
	asUser bool
	// Writable folders and mounts, what reuse tells containers apart by beside the image
	fixed []string
	// Variables set at docker run, those of the settings merged with the proxy's
	runEnv map[string]string
	// Variables and unset names of the commands of a login shell, fixed when the container was made
	initEnv   map[string]string
	initUnset []string
	// Sandbox folders of the host bound at /root and /workspace when sandbox files are kept
	binds []bind
	// Host folder mounted for the session and where the container sees it
	hostCwd, mount string
	// Labels for an egress setup, kept to find the container again
	egress string

	mu    sync.Mutex
	id    string
	image string
	// The image as the settings write it, every ${NAME} kept: what a log or a message says of it
	shown string
	// The image's entry point is the s6 overlay's init
	s6     bool
	labels map[string]string
	// Teardown in flight
	cleanup chan struct{}
	// Held while the container is made again
	recovering sync.Mutex
}

// The environment's shell over its container
type environment struct {
	*terminal.Shell
	box *container
}

// Makes the container of the environment, or finds the one an earlier run left, and takes the snapshot of its login shell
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
	volumes = append(volumes, readonly(files, folders, o.said)...)
	proxy, err := egressOf(spec.Terminal.Proxy(cfg))
	if err != nil {
		return nil, err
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
	c.runEnv, c.egress = proxy.merge(o.env), proxy.label()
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

// Builds the image when it is icebath's own, then reuses the container an earlier run left or runs a new one, and gives back to root what
// was handed to the host user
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
			Msg("Docker: image uses /init (s6-overlay) as entrypoint, so --init is left out and /run is mounted with exec.")
	}
	if c.o.snap {
		log.Warn().Msg(dockerconfig.SnapCompat + ": running without --init and no-new-privileges (snap Docker under AppArmor)")
	}
	labels := map[string]string{agentLabel: "1", taskLabel: label(c.o.task), profileLabel: identity(cfg, c.o.shared), egressLabel: c.egress}
	if m := workspaceTask.FindStringSubmatch(c.o.task); m != nil {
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

// Progress of an image build: its steps logged as they start, every other line at debug
func buildLog(line string, headline bool) {
	if headline {
		log.Info().Msg(line)
		return
	}
	log.Debug().Msg(line)
}

// Flags of docker run: the security ones the image and user decide, then the rest
func (c *container) runArgs() []string {
	c.mu.Lock()
	s6 := c.s6
	c.mu.Unlock()
	return append(securityArgs(c.asUser, s6, c.o.snap), c.args...)
}

// Words of a command of the runtime or of its flags as a person is told them: the program, the image and what the settings gave each as
// the settings write it, every ${NAME} kept, the rest as they are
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

// Mounts of the settings' volumes and the session's folder, and the writable sandbox folders: folders of the host kept between runs when
// sandbox files are kept, small in-memory ones otherwise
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

// Read only mounts of the files and folders the sandbox is handed, those not there as they should be left out. Words learn each mount
// a setting names as the setting writes it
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

// The container's id, forgotten as it goes
func (c *container) take() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := c.id
	c.id = ""
	return id
}

// Labels of the container as filters of docker ps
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

// Container an earlier run left with the same labels, a running one first, with its state
func (c *container) find(ctx context.Context) (string, string, bool) {
	args := append(append([]string{"ps", "-a"}, c.filters()...), "--format", "{{.ID}}\t{{.State}}")
	captured := c.docker.query(ctx, 10*time.Second, "docker ps probe failed, so a fresh container is started",
		"docker ps probe returned nonzero, so a fresh container is started", args...)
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

// Reuses the container an earlier run left: one on another image only when the image was chosen and can be had, one of an air-gapped
// sandbox only when it has no network, started again when it stopped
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
			about.Warn().Msg("Existing container runs another image, because the default Docker image changed. The existing sandbox is " +
				"kept. Approve the switch by setting Image on the Docker page of /sandbox (files in /root and /workspace carry over), or " +
				"set it to the image the sandbox runs to keep it and stop this notice.")
		case !imageReady(ctx, c.docker, image, shown):
			about.Warn().Msg("Existing container runs another image, and the Docker image could not be pulled, so the current sandbox is " +
				"kept until it can.")
		default:
			return remove(about, "Existing container runs another image than Image on the Docker page, so it is removed and a fresh one "+
				"started.")
		}
	}
	if !c.o.network {
		if mode := inspectValue(ctx, c.docker, id, "{{.HostConfig.NetworkMode}}", "docker inspect NetworkMode"); mode != "none" {
			about := log.With().Str("container", short(id)).Str("mode", cmp.Or(mode, "unknown")).Str("task", task).Str("profile", profile).
				Logger()
			return remove(about, "Existing container has a network while Network is off on the Docker page, so it is removed and a fresh one "+
				"started.")
		}
	}
	if state != "running" {
		if err := c.resume(ctx, id); err != nil {
			log.Warn().Str("container", short(id)).Str("state", state).Err(err).
				Msg("Failed to start existing container, so a fresh container is started.")
			return false
		}
	}
	c.set(id)
	log.Info().Str("container", short(id)).Str("task", task).Str("profile", profile).Str("prior_state", state).Msg("Reusing container")
	return true
}

// One value docker inspect formats of the container, empty when it can't say
func inspectValue(ctx context.Context, docker engine, id, format, what string) string {
	captured := docker.query(ctx, 10*time.Second, what+" failed", what+" returned nonzero", "inspect", "--format", format, id)
	if captured == nil {
		return ""
	}
	return strings.TrimSpace(captured.Stdout)
}

// Whether the image is there to run: icebath's own built, another found locally or pulled. Shown is the image as the settings write it,
// what the log says of it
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

// Starts a stopped container again
func (c *container) resume(ctx context.Context, id string) error {
	argv := []string{c.docker.program, "start", id}
	captured, err := c.docker.capture(ctx, 30*time.Second, argv[1:]...)
	if err != nil {
		return err
	}
	return captured.Err(argv)
}

// docker run of the container: detached, with tini as its init unless the image or snap Docker keeps it out, its labels, the folder it
// starts in, every flag, and sleep for ever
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

// Runs a new container, removing what a failed run left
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

// Variables handed each command, the forwarded ones and those the skills of the sessions read, with the names to unset
func (c *container) forwarded() (map[string]string, []string) {
	_, values := c.spec.Skills(c.r.skills)
	return c.spec.Terminal.Forward(c.spec.Config, values, c.o.forward...)
}

// Names of the variables handed each command, kept out of the shell's snapshot
func (c *container) names() []string {
	values, unset := c.forwarded()
	return append(slices.Collect(maps.Keys(values)), unset...)
}

// Starts bash in the container through docker exec, the variables handed to it named on the command line and valued through the client's
// environment, the profile's own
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
	argv = append(argv, "-c", terminal.Unset(script, unset))
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = c.docker.environ(values)
	terminal.NewSession(cmd)
	p, err := terminal.Start(cmd, stdin)
	if err != nil {
		return nil, err
	}
	p.Own(c.spec.Terminal.Supervisor)
	return p, nil
}

// Runs a teardown in the background, waited on by WaitCleanup and when icebath stops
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

// Leaves a container later runs reuse running, stripped of setuid bits, else stops it, hands its sandbox files back to the host user and
// removes it; force removes either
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

// Stops the container, hands its sandbox files back to the host user and removes it
func (r *registrant) remove(ctx context.Context, cfg *config.Config, docker engine, id string, binds []bind) {
	if _, err := docker.capture(ctx, 30*time.Second, "stop", "-t", "10", id); err != nil {
		log.Warn().Str("container", short(id)).Err(err).Msg("docker stop timed out / failed")
	}
	if len(binds) > 0 {
		r.handBack(ctx, cfg, docker, id, binds)
	}
	if _, err := docker.capture(ctx, 30*time.Second, "rm", "-f", id); err != nil {
		log.Warn().Str("container", short(id)).Err(err).Msg("docker rm -f failed")
	}
}

// Runs the command, once more when its container was removed behind icebath's back and made again, after moving the container to the
// image the settings chose since it was made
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

// Makes a container that was removed behind icebath's back again, when its sandbox is one later runs reuse
func (e *environment) RecoverGone(ctx context.Context, output string) bool {
	gone := slices.ContainsFunc(goneMarkers, func(marker string) bool { return strings.Contains(output, marker) })
	return gone && e.box.o.reuse && e.box.recreate(ctx)
}

// Finds the container again, or runs a new one, and takes the snapshot of its shell anew
func (c *container) recreate(ctx context.Context) bool {
	c.recovering.Lock()
	defer c.recovering.Unlock()
	old := c.take()
	log.Warn().Str("container", short(old)).Msg("Container appears to be gone, so it is recovered")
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

// Moves the container to the image the settings chose since it was made: the old one stopped, its files handed back and removed, a new
// one run on the image, whose /root and /workspace carry over when sandbox files are kept
func (c *container) follow(ctx context.Context) error {
	cfg := c.spec.Config
	want := cmp.Or(strings.TrimSpace(cfg.GetString(dockerconfig.Image)), sandbox.Image)
	// The image as the settings write it, what the log and a failure say of it
	told := cmp.Or(terminal.Written(cfg, dockerconfig.Image), sandbox.Image)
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
	log.Info().Str("from", shown).Str("to", told).Msg("Image on the Docker page changed, so the sandbox moves to it")
	c.r.remove(ctx, cfg, c.docker, c.take(), c.binds)
	c.mu.Lock()
	c.image, c.shown = want, told
	c.mu.Unlock()
	if err := c.start(ctx, c.shell.Cwd()); err != nil {
		return fmt.Errorf("moving the Docker sandbox to %s: %w", told, err)
	}
	c.shell.Init(ctx)
	c.shell.MarkRecreated()
	return nil
}

// Stops a workspace's container when it goes idle rather than removing it, so the workspace's next session starts it again; any other
// is cleaned up
func (e *environment) StopIdle() error {
	c := e.box
	if !workspaceTask.MatchString(c.o.task) {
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

// Waits for the teardown in flight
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

// Container of the environment and the program that runs it
func (e *environment) Box() (string, string) {
	return e.box.current(), e.box.docker.program
}

// Environment of the profile the docker of ExecPrefix runs in, which names the daemon the container is on
func (e *environment) ExecEnv() map[string]string {
	return maps.Clone(e.box.docker.env)
}

// docker exec into the container as the user, stdin kept open when interactive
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
