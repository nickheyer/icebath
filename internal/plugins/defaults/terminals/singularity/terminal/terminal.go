package terminal

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	singularityconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/lotekrelay/icebath/v2/internal/skills"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	terminalconfig "github.com/lotekrelay/icebath/v2/internal/terminal/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

const (
	// Backend identifier for terminal.backend.
	name = "singularity"
	// Apptainer installation documentation URL.
	installURL = "https://apptainer.org/docs/admin/main/installation.html"
	// Container mount path for the profile directory, accessible by any invoking user.
	home = "/opt/icebath"
)

// registrant implements the Singularity/Apptainer terminal backend.
type registrant struct {
	// Host terminal providing the profile environment.
	host *terminal.Terminal
	// Skill registry providing mounts and dependencies.
	skills *skills.Registry

	mu sync.Mutex
	// Scratch directories used in this run, cleaned up on exit.
	scratches []string
	// Cached scratch disk usage check result.
	usage struct {
		stamp time.Time
		set   bool
		over  bool
	}
	// Serializes .sif image builds.
	building sync.Mutex
	// Cached --version probe results for doctor checks.
	versions *terminal.Probes[told]
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	host := registry.Host()
	registry.Register(&registrant{host: host, skills: skillset, versions: terminal.NewProbes[told](host)})
}

// told stores the captured output or error from running --version.
type told struct {
	captured *terminal.Captured
	err      error
}

func (r *registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:      name,
		Title:     "Singularity/Apptainer",
		About:     "A rootless Apptainer container for shared clusters",
		Where:     "a Singularity container (Linux)",
		Remote:    true,
		Container: true,
		Isolated:  true,
		Home:      home,
		Cwd:       "~",
		Check:     r.check,
		Doctor:    r.doctor,
		Prepare:   r.prepare,
		Readies:   "Builds the .sif image for sandboxes, so the first command does not wait for a build.",
		Image:     singularityconfig.Image,
		Create:    r.create,
	}}
}

// apptainer pairs the resolved binary path with the profile environment.
type apptainer struct {
	exe string
	env map[string]string
}

// program locates apptainer or singularity on the profile PATH (preferring apptainer).
func (r *registrant) program(cfg *config.Config) apptainer {
	env := r.host.ChildEnv(cfg, nil)
	for _, candidate := range []string{"apptainer", "singularity"} {
		if exe := packages.Lookup(candidate, env); exe != candidate {
			return apptainer{exe: exe, env: env}
		}
	}
	return apptainer{env: env}
}

// capture executes the binary with args in the profile environment and returns captured output.
func (a apptainer) capture(ctx context.Context, timeout time.Duration, args ...string) (*terminal.Captured, error) {
	return terminal.Capture(ctx, append([]string{a.exe}, args...), timeout, proc.Environ(a.env))
}

// selected reports whether Singularity is the active terminal backend in cfg.
func selected(cfg *config.Config) bool {
	return cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)), name)
}

// check verifies that apptainer or singularity is installed and responds to --version.
func (r *registrant) check(cfg *config.Config) error {
	found := r.program(cfg)
	if found.exe == "" {
		return notInstalled(cfg)
	}
	return broken(cfg, found.exe, found.version(context.Background()))
}

// notInstalled logs and returns a MissingError when neither apptainer nor singularity is available.
func notInstalled(cfg *config.Config) error {
	if selected(cfg) {
		log.Error().
			Msg("Singularity backend selected but neither 'apptainer' nor 'singularity' is on PATH. Install Apptainer: " + installURL)
	}
	return &terminal.MissingError{Reason: "Neither apptainer nor singularity is on your PATH. Install Apptainer from " + installURL + "."}
}

// version runs --version with a 5-second timeout.
func (a apptainer) version(ctx context.Context) told {
	captured, err := a.capture(ctx, 5*time.Second, "--version")
	return told{captured: captured, err: err}
}

// version queries --version via the probe cache, reusing recent results when allowed.
func (r *registrant) version(found apptainer, recent bool) told {
	return r.versions.Ask(terminal.ProbeKey([]string{found.exe, "--version"}, found.env), recent, func(ctx context.Context) told {
		return found.version(ctx)
	})
}

// broken returns an error if the --version probe timed out, failed to start, or exited non-zero.
func broken(cfg *config.Config, exe string, run told) error {
	why := ""
	switch {
	case errors.Is(run.err, terminal.ErrTimedOut):
		why = "timed out after 5 seconds"
	case run.err != nil:
		why = "could not run: " + strings.TrimRight(run.err.Error(), ".")
	case run.captured.Code != 0:
		why = fmt.Sprintf("ended with exit code %d", run.captured.Code)
	}
	if why == "" {
		return nil
	}
	text := fmt.Sprintf("Apptainer is installed, but `%s --version` %s, so the installation looks broken. Install Apptainer again from %s.",
		filepath.Base(exe), why, installURL)
	if selected(cfg) {
		log.Error().Msg(text)
	}
	return errors.New(text)
}

// available verifies that apptainer or singularity is on PATH and responds to version.
func (r *registrant) available(ctx context.Context, cfg *config.Config) (apptainer, error) {
	found := r.program(cfg)
	exe := found.exe
	if exe == "" {
		return apptainer{}, &terminal.MissingError{Reason: "Neither apptainer nor singularity is on your PATH. Install Apptainer from " + installURL +
			" or ensure Singularity is on your PATH."}
	}
	captured, err := found.capture(ctx, 10*time.Second, "version")
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		return apptainer{}, fmt.Errorf("`%s version` timed out after 10 seconds.", filepath.Base(exe))
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		return apptainer{}, fmt.Errorf("Could not execute %s.", filepath.Base(exe))
	case err != nil:
		return apptainer{}, fmt.Errorf("`%s version` could not run: %w", filepath.Base(exe), err)
	case captured.Code != 0:
		return apptainer{}, fmt.Errorf("`%s version` failed with exit code %d: %s", filepath.Base(exe), captured.Code,
			strings.TrimSpace(captured.Stderr))
	}
	return found, nil
}

// doctor checks whether Apptainer or Singularity is installed and functioning.
func (r *registrant) doctor(cfg *config.Config, _ string, recent bool) ([]terminal.Check, error) {
	found := r.program(cfg)
	if found.exe == "" {
		return []terminal.Check{{Label: "Apptainer", State: "Not installed", Detail: "Neither apptainer nor singularity is on your PATH.",
			Fix: "Install Apptainer from " + installURL + "."}}, notInstalled(cfg)
	}
	return []terminal.Check{{OK: true, Label: "Apptainer", State: "Installed", Detail: "Found " + found.exe + "."}},
		broken(cfg, found.exe, r.version(found, recent))
}

// prepare verifies the binary and prebuilds the configured .sif sandbox image.
func (r *registrant) prepare(ctx context.Context, cfg *config.Config, _ string, say func(line string)) error {
	found, err := r.available(ctx, cfg)
	if err != nil {
		return err
	}
	used, shown := images(cfg)
	say("Found " + filepath.Base(found.exe) + ". Sandboxes start from the image " + shown + ".")
	image, err := r.sif(ctx, cfg, used, shown, found, say)
	if err != nil {
		return err
	}
	// Display the unexpanded configured image if no separate .sif file was built.
	if image == used {
		image = shown
	}
	say("The sandbox image " + image + " is ready.")
	return nil
}

// Sweep removes icebath scratch entries and persistent overlays created during this run.
func (r *registrant) Sweep() {
	r.mu.Lock()
	scratches := r.scratches
	r.mu.Unlock()
	for _, scratch := range scratches {
		for _, p := range entries(scratch) {
			os.RemoveAll(p)
			log.Info().Msgf("Removed orphaned: %s", p)
		}
	}
}
