package terminal

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	dockerconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal/sandbox"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Backend name registered under terminal.backend.
const name = "docker"

// registrant implements the Docker terminal backend and caches daemon probes.
type registrant struct {
	// Host terminal environment manager.
	host *terminal.Terminal
	// Skills registry for credential mounts and forwarded variables.
	skills *skills.Registry

	mu sync.Mutex
	// Cached daemon capabilities keyed by daemon ID.
	cgroups, storage map[string]probe
	// Profiles already pruned for orphan containers in this process.
	reaped map[string]bool
	// Cached user-namespace remapping status by daemon ID.
	remaps map[string]bool
	// Sandbox directories that already logged a privilege-strip failure.
	warned map[string]bool
	// Serializes internal egress network and forwarder setup.
	egressMu sync.Mutex
	// Cached Docker Desktop VM detection by daemon ID.
	desktop map[string]probe
	// Cached docker version and container listing probes.
	versions *terminal.Probes[asked]
	listings *terminal.Probes[*terminal.Captured]
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	host := registry.Host()
	registry.Register(&registrant{host: host, skills: skillset, cgroups: map[string]probe{}, storage: map[string]probe{},
		reaped: map[string]bool{}, remaps: map[string]bool{}, warned: map[string]bool{}, desktop: map[string]probe{},
		versions: terminal.NewProbes[asked](host), listings: terminal.NewProbes[*terminal.Captured](host)})
}

// Timeouts for readiness checks and doctor diagnostics.
const (
	checkWait  = 5 * time.Second
	doctorWait = 10 * time.Second
)

// asked records the result and timing of a docker version probe.
type asked struct {
	captured *terminal.Captured
	err      error
	limit    time.Duration
	took     time.Duration
}

// version runs docker version with a timeout.
func (e engine) version(ctx context.Context, limit time.Duration) asked {
	began := time.Now()
	captured, err := e.capture(ctx, limit, "version")
	return asked{captured: captured, err: err, limit: limit, took: time.Since(began)}
}

// version returns a cached or fresh docker version probe.
func (r *registrant) version(docker engine, recent bool) asked {
	return r.versions.Ask(terminal.ProbeKey([]string{docker.program, "version"}, docker.env), recent, func(ctx context.Context) asked {
		return docker.version(ctx, doctorWait)
	})
}

// notInstalled returns an error when neither Docker nor Podman is installed.
func notInstalled() error {
	return &terminal.MissingError{Reason: "Docker is not installed: no docker program is on your PATH or in the usual places. Install Docker or " +
		"Podman, or set Engine under Advanced in /sandbox."}
}

// unanswered converts a docker version result into an error if the daemon is unavailable.
func unanswered(docker engine, run asked) error {
	runtime, shown := runtimeName(docker.program), docker.shown
	switch {
	case errors.Is(run.err, terminal.ErrTimedOut) || run.err == nil && run.limit > checkWait && run.took > checkWait:
		return fmt.Errorf("%s is installed, but `%s version` timed out after 5 seconds; the daemon may not be running. %s", runtime, shown,
			startHint(docker.program))
	case run.err != nil:
		return fmt.Errorf("%s is installed, but `%s version` failed to run: %v. %s", runtime, shown, run.err, startHint(docker.program))
	case run.captured.Code != 0:
		return fmt.Errorf("%s is installed, but its daemon is not running: `%s version` exited with code %d. %s", runtime, shown,
			run.captured.Code, startHint(docker.program))
	}
	return nil
}

func (r *registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:      name,
		Title:     "Docker",
		About:     "A locked-down Docker container on this computer",
		Where:     "a Docker container (Linux)",
		Remote:    true,
		Container: true,
		Isolated:  true,
		Exposed:   exposed,
		Home:      terminal.SandboxProfile,
		Shared:    shared,
		Mount:     mount,
		Mounts:    mountsCwd,
		Unmount:   r.unmount,
		Kept:      keptFolders,
		Check:     r.check,
		Doctor:    r.doctor,
		Prepare:   r.prepare,
		Readies:   "Builds the icebath sandbox image or pulls the configured image ahead of time.",
		Image:     dockerconfig.Image,
		Streams:   true,
		Switch:    r.imageSwitch,
		Decide:    decide,
		Create:    r.create,
	}}
}

// imageSwitch reports a pending default image change for existing containers.
func (r *registrant) imageSwitch(cfg *config.Config) *terminal.Switch {
	docker := r.engine(cfg)
	if docker.program == "" {
		return nil
	}
	image := strings.TrimSpace(cfg.GetString(dockerconfig.Image))
	current, containers := r.pendingSwitch(cfg, docker, image, false)
	if current == "" {
		return nil
	}
	return &terminal.Switch{Current: current, Target: image, Sandboxes: containers}
}

// decide pins the current container image or approves switching to the target image.
func decide(cfg *config.Config, s *terminal.Switch, approve bool) (string, error) {
	image := s.Current
	if approve {
		image = s.Target
	}
	return image, cfg.Set(dockerconfig.Image, image)
}

// shared returns the container sharing key for a profile and working directory.
func shared(cfg *config.Config, dir string) string {
	if !cfg.GetBool(terminalconfig.ContainerPersistent) {
		return ""
	}
	if key := strings.TrimSpace(cfg.GetString(dockerconfig.SharedContainerKey)); key != "" {
		return "shared:" + key
	}
	if cfg.GetBool(dockerconfig.MountCwd) && dir != "" {
		return workspaceKey(dir)
	}
	return "default"
}

// check verifies that Docker or Podman is installed and responsive.
func (r *registrant) check(cfg *config.Config) error {
	found := r.engine(cfg)
	if found.program == "" {
		return notInstalled()
	}
	return unanswered(found, found.version(context.Background(), checkWait))
}

// Hint appended to connection errors.
const switchHint = "choose another place to run commands in /sandbox"

// available verifies that the container runtime binary and daemon are ready.
func (r *registrant) available(ctx context.Context, cfg *config.Config) (engine, error) {
	unavailable := func(text, reason, hint string) (engine, error) {
		log.Error().Msg(text)
		return engine{}, terminal.NewConnectionError(reason, hint)
	}
	found := r.engine(cfg)
	// Use the unexpanded binary path in user-facing messages.
	docker := found.shown
	if found.program == "" {
		return unavailable("Docker backend selected but no docker executable was found in PATH or known install locations. Install Docker Desktop and ensure "+
			"the CLI is available.", "Docker is not installed: no docker program is on your PATH or in the usual places.",
			"Install Docker or add it to your PATH, then try again, or "+switchHint+".")
	}
	captured, err := found.capture(ctx, 5*time.Second, "version")
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		return unavailable("Docker backend selected but '"+docker+" version' timed out. The Docker daemon may not be running.",
			"Docker is not responding: `"+docker+" version` timed out after 5 seconds.",
			"Start Docker, such as with `systemctl start docker` or by opening Docker Desktop, then try again, or "+switchHint+".")
	case err != nil:
		return unavailable("Docker backend selected but the resolved docker executable '"+docker+"' could not be executed.",
			"The docker binary at "+docker+" could not be executed.", "Repair the Docker installation, then try again.")
	case captured.Code != 0:
		return unavailable(fmt.Sprintf("Docker backend selected but '%s version' failed (exit code %d, stderr=%s)", docker, captured.Code, strings.TrimSpace(captured.Stderr)),
			strings.TrimSpace(fmt.Sprintf("Docker is installed, but `%s version` failed with exit code %d. %s", docker, captured.Code, stderrSentence(captured.Stderr))),
			"Start Docker, or add your user to the docker group, then try again, or "+switchHint+".")
	}
	return found, nil
}

// stderrSentence formats a single-line stderr message as a sentence.
func stderrSentence(stderr string) string {
	if stderr = strs.Line(stderr); stderr != "" {
		return "Output: " + strs.Sentence(stderr)
	}
	return ""
}

// doctor checks the container runtime, daemon status, configured image, and pending image switches.
func (r *registrant) doctor(cfg *config.Config, _ string, recent bool) ([]terminal.Check, error) {
	found := r.engine(cfg)
	docker := found.program
	if docker == "" {
		return []terminal.Check{{Label: "Engine", State: "Not installed", Detail: "No docker or podman program is on your PATH or in the " +
			"usual places.", Fix: "Install Docker from docs.docker.com/get-docker or Podman from podman.io, or set Engine to where yours " +
			"is.", Setting: terminalconfig.ContainerProgram}}, notInstalled()
	}
	runtime := runtimeName(docker)
	checks := []terminal.Check{{OK: true, Label: runtime, State: "Installed", Detail: "Found at " + found.shown + "."}}
	run := r.version(found, recent)
	if run.err != nil || run.captured.Code != 0 {
		fix := "Start Docker: open Docker Desktop, or run `systemctl start docker`."
		if runtime == "Podman" {
			fix = "Start Podman with `podman machine start`."
		}
		checks = append(checks, terminal.Check{Label: "Daemon", State: "Not running", Detail: runtime + " is installed, but its daemon " +
			"is not responding.", Fix: fix})
	} else {
		checks = append(checks, terminal.Check{OK: true, Label: "Daemon", State: "Running"})
	}
	image := strings.TrimSpace(cfg.GetString(dockerconfig.Image))
	if current, containers := r.pendingSwitch(cfg, found, image, recent); current != "" {
		// Display the configured image using its unexpanded expression.
		told := terminal.Written(cfg, dockerconfig.Image)
		checks = append(checks, terminal.Check{Label: "Switch", State: "Waiting", Detail: fmt.Sprintf("%s still run %s, but the image "+
			"is now %s.", strings.Join(containers, ", "), current, told), Fix: fmt.Sprintf("Set Image to %s to move them, keeping the "+
			"files in /root and /workspace, or to %s to keep the old image.", told, current), Setting: dockerconfig.Image})
	}
	return checks, unanswered(found, run)
}

// pendingSwitch finds existing containers using a different image when the image is unpinned.
func (r *registrant) pendingSwitch(cfg *config.Config, docker engine, image string, recent bool) (string, []string) {
	if pinned(cfg) {
		return "", nil
	}
	shared := strings.TrimSpace(cfg.GetString(dockerconfig.SharedContainerKey))
	args := []string{"ps", "-a", "--filter", "label=" + agentLabel + "=1", "--filter", "label=" + profileLabel + "=" + identity(cfg, shared),
		"--format", "{{.Names}}\t{{.Image}}"}
	listing := r.listings.Ask(terminal.ProbeKey(append([]string{docker.program}, args...), docker.env), recent,
		func(ctx context.Context) *terminal.Captured {
			return docker.query(ctx, doctorWait, "sandbox image switch probe failed", "docker ps exited", args...)
		})
	if listing == nil {
		return "", nil
	}
	stale := map[string][]string{}
	var order []string
	for _, line := range strings.Split(strings.TrimSpace(listing.Stdout), "\n") {
		container, running, _ := strings.Cut(line, "\t")
		if running == "" || running == image {
			continue
		}
		if _, seen := stale[running]; !seen {
			order = append(order, running)
		}
		stale[running] = append(stale[running], container)
	}
	if len(order) == 0 {
		return "", nil
	}
	current := order[0]
	var containers []string
	for _, running := range order {
		if len(stale[running]) > len(stale[current]) {
			current = running
		}
		containers = append(containers, stale[running]...)
	}
	slices.Sort(containers)
	return current, containers
}

// prepare verifies the container runtime and builds or pulls the configured sandbox image.
func (r *registrant) prepare(ctx context.Context, cfg *config.Config, _ string, say func(line string)) error {
	found := r.engine(cfg)
	if found.program == "" {
		say("Neither Docker nor Podman is on your PATH.")
		say("Install Docker from https://docs.docker.com/get-docker/ or Podman from https://podman.io/docs/installation.")
		return errors.New("Docker or Podman is not installed. Install one of them and retry setup.")
	}
	say("Found " + runtimeName(found.program) + " at " + found.shown + ".")
	docker, err := r.available(ctx, cfg)
	if err != nil {
		if broken, ok := errors.AsType[*terminal.ConnectionError](err); ok {
			return fmt.Errorf("%s %s", broken.Reason, broken.Hint)
		}
		return err
	}
	image := strings.TrimSpace(cfg.GetString(dockerconfig.Image))
	// Use the unexpanded image expression in output lines and errors.
	told := terminal.Written(cfg, dockerconfig.Image)
	if sandbox.Default(image) {
		built := false
		err := sandbox.Ensure(ctx, docker.program, docker.env, image, func(line string, headline bool) {
			buildLog(line, headline)
			if headline {
				built = true
				say("  " + line)
			}
		})
		if err != nil {
			return fmt.Errorf("%w\nThe first Docker sandbox will retry the build on startup.", err)
		}
		if !built {
			say("The sandbox image " + told + " is ready.")
		}
		return nil
	}
	say("Pulling image " + told + " if not already present.")
	if !imageReady(ctx, docker, image, told) {
		return fmt.Errorf("Could not pull image %s. Check Image in the Docker settings of /sandbox.", told)
	}
	say("The sandbox image " + told + " is ready.")
	return nil
}
