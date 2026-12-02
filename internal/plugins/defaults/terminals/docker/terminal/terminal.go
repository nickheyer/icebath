package terminal

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	dockerconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/docker/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal/sandbox"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Value of terminal.backend that picks the backend
const name = "docker"

// The Docker backend, and what it learned of the runtimes it reached
type registrant struct {
	// Host whose environment of a profile the runtime's program runs in
	host *terminal.Terminal
	// Skills whose folders and needs a sandbox is handed
	skills *skills.Registry

	mu sync.Mutex
	// What each daemon supports, by the key of the daemon
	cgroups, storage map[string]probe
	// Profiles whose stray containers this run swept
	reaped map[string]bool
	// Whether each daemon remaps users, by its key
	remaps map[string]bool
	// Sandbox folders a failed privilege strip was warned of
	warned map[string]bool
	// What `docker version` and the listing of a profile's sandboxes last said for the page of the place, by what each asked
	versions *terminal.Probes[asked]
	listings *terminal.Probes[*terminal.Captured]
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	host := registry.Host()
	registry.Register(&registrant{host: host, skills: skillset, cgroups: map[string]probe{}, storage: map[string]probe{},
		reaped: map[string]bool{}, remaps: map[string]bool{}, warned: map[string]bool{}, versions: terminal.NewProbes[asked](host),
		listings: terminal.NewProbes[*terminal.Captured](host)})
}

// Longest `docker version` is waited for where a check says whether the daemon answers, and where the page of the place lists how it
// stands, which lists the sandboxes too
const (
	checkWait  = 5 * time.Second
	doctorWait = 10 * time.Second
)

// What one run of `docker version` came to: what it printed and how it ended, or why it did not run; and the most it was waited for and
// how long it took
type asked struct {
	captured *terminal.Captured
	err      error
	limit    time.Duration
	took     time.Duration
}

// Runs `docker version` of the runtime, waited for as long as the limit
func (e engine) version(ctx context.Context, limit time.Duration) asked {
	began := time.Now()
	captured, err := e.capture(ctx, limit, "version")
	return asked{captured: captured, err: err, limit: limit, took: time.Since(began)}
}

// What `docker version` of the runtime says for the page of the place, an answer a few seconds old taken where recent allows
func (r *registrant) version(docker engine, recent bool) asked {
	return r.versions.Ask(terminal.ProbeKey([]string{docker.program, "version"}, docker.env), recent, func(ctx context.Context) asked {
		return docker.version(ctx, doctorWait)
	})
}

// Refusal of a computer with no docker or podman program
func notInstalled() error {
	return &terminal.MissingError{Reason: "Docker is not installed: no docker program is on your PATH or in the usual places. Install Docker or " +
		"Podman, or set Engine under Advanced in /sandbox."}
}

// Why the daemon of the runtime can't be used, as a check that waits for it as long as checkWait says it, from what a run of `docker
// version` came to; one that ran longer than that is one a check got no answer from. Nil when it answered. The program is said as the
// setting that names it writes it
func unanswered(docker engine, run asked) error {
	runtime, shown := runtimeName(docker.program), docker.shown
	switch {
	case errors.Is(run.err, terminal.ErrTimedOut) || run.err == nil && run.limit > checkWait && run.took > checkWait:
		return fmt.Errorf("%s is installed, but `%s version` got no answer within 5 seconds, so its daemon is not running. %s", runtime, shown,
			startHint(docker.program))
	case run.err != nil:
		return fmt.Errorf("%s is installed, but `%s version` could not run: %v. %s", runtime, shown, run.err, startHint(docker.program))
	case run.captured.Code != 0:
		return fmt.Errorf("%s is installed, but its daemon is not running: `%s version` ended with exit code %d. %s", runtime, shown,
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
		Check:     r.check,
		Doctor:    r.doctor,
		Prepare:   r.prepare,
		Readies:   "Builds icebath's sandbox image, or downloads the image you chose, so the first command waits for neither.",
		Image:     dockerconfig.Image,
		Streams:   true,
		Switch:    r.imageSwitch,
		Decide:    decide,
		Create:    r.create,
	}}
}

// Image change the profile's sandboxes wait on, nil when the image was chosen or every sandbox runs it
func (r *registrant) imageSwitch(cfg *config.Config) *terminal.Switch {
	docker := r.engine(cfg)
	if docker.program == "" {
		return nil
	}
	image := cmp.Or(strings.TrimSpace(cfg.GetString(dockerconfig.Image)), sandbox.Image)
	current, containers := r.pendingSwitch(cfg, docker, image, false)
	if current == "" {
		return nil
	}
	return &terminal.Switch{Current: current, Target: image, Sandboxes: containers}
}

// Pins the image the sandboxes run, or with approve the new one they move to as they start again
func decide(cfg *config.Config, s *terminal.Switch, approve bool) (string, error) {
	image := s.Current
	if approve {
		image = s.Target
	}
	return image, cfg.Set(dockerconfig.Image, image)
}

// Key of the container the sessions of the profile working in dir share: the shared name's for every profile, else one per workspace
// when the working folder is mounted, else the profile's; one per session when sandbox files are not kept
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

// Why Docker can't run here for the profile: no program, or a daemon that doesn't answer
func (r *registrant) check(cfg *config.Config) error {
	found := r.engine(cfg)
	if found.program == "" {
		return notInstalled()
	}
	return unanswered(found, found.version(context.Background(), checkWait))
}

// Hint of the failures a command reads: switching away from Docker
const switchHint = "choose another place to run commands in /sandbox"

// The runtime of the profile when its program and daemon answer, else a connection error saying what to do
func (r *registrant) available(ctx context.Context, cfg *config.Config) (engine, error) {
	unavailable := func(text, reason, hint string) (engine, error) {
		log.Error().Msg(text)
		return engine{}, terminal.NewConnectionError(reason, hint)
	}
	found := r.engine(cfg)
	// The program is said as the setting that names it writes it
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
			"Docker does not answer: `"+docker+" version` got no answer within 5 seconds.",
			"Start Docker, such as with `systemctl start docker` or by opening Docker Desktop, then try again, or "+switchHint+".")
	case err != nil:
		return unavailable("Docker backend selected but the resolved docker executable '"+docker+"' could not be executed.",
			"The docker program at "+docker+" could not be run.", "Repair the Docker installation, then try again.")
	case captured.Code != 0:
		return unavailable(fmt.Sprintf("Docker backend selected but '%s version' failed (exit code %d, stderr=%s)", docker, captured.Code, strings.TrimSpace(captured.Stderr)),
			strings.TrimSpace(fmt.Sprintf("Docker is installed, but `%s version` failed with exit code %d. %s", docker, captured.Code, said(captured.Stderr))),
			"Start Docker, or add your user to the docker group, then try again, or "+switchHint+".")
	}
	return found, nil
}

// What a program wrote to stderr as a sentence saying so, empty when it wrote nothing
func said(stderr string) string {
	if stderr = strs.Line(stderr); stderr != "" {
		return "It said: " + strs.Sentence(stderr)
	}
	return ""
}

// Installed program, whether its daemon answers, the image, and a switch of image waiting for the person; and why Docker can't run as
// check says it, from the same run of `docker version`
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
			"does not answer.", Fix: fix})
	} else {
		checks = append(checks, terminal.Check{OK: true, Label: "Daemon", State: "Running"})
	}
	image := cmp.Or(strings.TrimSpace(cfg.GetString(dockerconfig.Image)), sandbox.Image)
	if current, containers := r.pendingSwitch(cfg, found, image, recent); current != "" {
		// The image of the settings is said as they write it
		told := cmp.Or(terminal.Written(cfg, dockerconfig.Image), sandbox.Image)
		checks = append(checks, terminal.Check{Label: "Switch", State: "Waiting", Detail: fmt.Sprintf("%s still run %s, but the image "+
			"is now %s.", strings.Join(containers, ", "), current, told), Fix: fmt.Sprintf("Set Image to %s to move them, keeping the "+
			"files in /root and /workspace, or to %s to keep the old image.", told, current), Setting: dockerconfig.Image})
	}
	return checks, unanswered(found, run)
}

// Image the profile's sandboxes run that the default image has since changed from, the one most of them run, and the containers on
// another image; none when the image was chosen, which replaces them as they start. Recent takes a listing a few seconds old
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

// Finds the runtime and readies the image: icebath's own built from its Dockerfile, another pulled when it isn't here
func (r *registrant) prepare(ctx context.Context, cfg *config.Config, _ string, say func(line string)) error {
	found := r.engine(cfg)
	if found.program == "" {
		say("Neither Docker nor Podman is on your PATH.")
		say("Install Docker from https://docs.docker.com/get-docker/ or Podman from https://podman.io/docs/installation.")
		return errors.New("Docker or Podman is not installed. Install one of them, then set up Docker again.")
	}
	say("Found " + runtimeName(found.program) + " at " + found.shown + ".")
	docker, err := r.available(ctx, cfg)
	if err != nil {
		if broken, ok := errors.AsType[*terminal.ConnectionError](err); ok {
			return fmt.Errorf("%s %s", broken.Reason, broken.Hint)
		}
		return err
	}
	image := cmp.Or(strings.TrimSpace(cfg.GetString(dockerconfig.Image)), sandbox.Image)
	// The image as the settings write it, what the lines and a failure say of it
	told := cmp.Or(terminal.Written(cfg, dockerconfig.Image), sandbox.Image)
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
			return fmt.Errorf("%w\nThe first Docker sandbox to start tries the build again.", err)
		}
		if !built {
			say("The sandbox image " + told + " is ready.")
		}
		return nil
	}
	say("Getting the image " + told + ", unless it is here already.")
	if !imageReady(ctx, docker, image, told) {
		return fmt.Errorf("The image %s could not be downloaded. Check its name in Image, on the Docker page of /sandbox.", told)
	}
	say("The sandbox image " + told + " is ready.")
	return nil
}
