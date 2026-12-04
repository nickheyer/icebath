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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/packages"
	singularityconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/terminals/singularity/config"
	"github.com/nickheyer/icebath/v2/internal/skills"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	terminalconfig "github.com/nickheyer/icebath/v2/internal/terminal/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

const (
	// Value of terminal.backend that picks the backend
	name = "singularity"
	// Where to get Apptainer
	installURL = "https://apptainer.org/docs/admin/main/installation.html"
	// Where an instance sees the profile folder: one any user reaches, as instances run as the user
	home = "/opt/icebath"
)

// The Singularity backend, and what it keeps across its instances
type registrant struct {
	// Host whose environment of a profile the program runs in
	host *terminal.Terminal
	// Skills whose folders and needs an instance is handed
	skills *skills.Registry

	mu sync.Mutex
	// Scratch folders instances of this run used, swept as icebath stops
	scratches []string
	// Last verdict on the scratch folder's size, and when it was taken
	usage struct {
		stamp time.Time
		set   bool
		over  bool
	}
	// Held while a .sif image is built
	building sync.Mutex
	// What `--version` of the program last came to for the page of the place, by what it asked
	versions *terminal.Probes[told]
}

func Register(registry *terminal.Registry, skillset *skills.Registry) {
	host := registry.Host()
	registry.Register(&registrant{host: host, skills: skillset, versions: terminal.NewProbes[told](host)})
}

// What one run of `--version` came to: what it printed and how it ended, or why it did not run
type told struct {
	captured *terminal.Captured
	err      error
}

func (r *registrant) Backends() []terminal.Backend {
	return []terminal.Backend{{
		Name:      name,
		Title:     "Singularity/Apptainer",
		About:     "A rootless Apptainer container, as on shared clusters",
		Where:     "a Singularity container (Linux)",
		Remote:    true,
		Container: true,
		Isolated:  true,
		Home:      home,
		Cwd:       "~",
		Check:     r.check,
		Doctor:    r.doctor,
		Prepare:   r.prepare,
		Readies:   "Builds the .sif image that sandboxes start from, so the first command waits for no build.",
		Image:     singularityconfig.Image,
		Create:    r.create,
	}}
}

// Apptainer or Singularity program of a profile and the environment it runs in, the profile's own, whose variables its settings read
type apptainer struct {
	exe string
	env map[string]string
}

// The apptainer or singularity program on the PATH of the profile's environment, apptainer first. Exe empty when neither is installed
func (r *registrant) program(cfg *config.Config) apptainer {
	env := r.host.ChildEnv(cfg, nil)
	for _, candidate := range []string{"apptainer", "singularity"} {
		if exe := packages.Lookup(candidate, env); exe != candidate {
			return apptainer{exe: exe, env: env}
		}
	}
	return apptainer{env: env}
}

// Runs the program with the arguments to its end in the profile's environment, its output captured
func (a apptainer) capture(ctx context.Context, timeout time.Duration, args ...string) (*terminal.Captured, error) {
	return terminal.Capture(ctx, append([]string{a.exe}, args...), timeout, proc.Environ(a.env))
}

// Whether the profile's commands run in Singularity, which its checks are logged for. Listing the backends checks the others too
func selected(cfg *config.Config) bool {
	return cfg != nil && strings.EqualFold(strings.TrimSpace(cfg.GetString(terminalconfig.Backend)), name)
}

// Why the backend can't run: no program, or one that fails to tell its version. Logged when it is the backend in use, as a listing of
// every backend checks it too
func (r *registrant) check(cfg *config.Config) error {
	found := r.program(cfg)
	if found.exe == "" {
		return notInstalled(cfg)
	}
	return broken(cfg, found.exe, found.version(context.Background()))
}

// Refusal of a computer with neither program, logged when it is the backend in use
func notInstalled(cfg *config.Config) error {
	if selected(cfg) {
		log.Error().
			Msg("Singularity backend selected but neither 'apptainer' nor 'singularity' is on PATH. Install Apptainer: " + installURL)
	}
	return &terminal.MissingError{Reason: "Neither apptainer nor singularity is on your PATH. Install Apptainer from " + installURL + "."}
}

// Runs `--version` of the program, waited for five seconds
func (a apptainer) version(ctx context.Context) told {
	captured, err := a.capture(ctx, 5*time.Second, "--version")
	return told{captured: captured, err: err}
}

// What `--version` of the program says for the page of the place, an answer a few seconds old taken where recent allows
func (r *registrant) version(found apptainer, recent bool) told {
	return r.versions.Ask(terminal.ProbeKey([]string{found.exe, "--version"}, found.env), recent, func(ctx context.Context) told {
		return found.version(ctx)
	})
}

// Why the program at exe looks broken from what its `--version` came to, logged when it is the backend in use. nil when it answered
func broken(cfg *config.Config, exe string, run told) error {
	why := ""
	switch {
	case errors.Is(run.err, terminal.ErrTimedOut):
		why = "got no answer within 5 seconds"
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

// The program of the profile when it answers, otherwise why it can't be used
func (r *registrant) available(ctx context.Context, cfg *config.Config) (apptainer, error) {
	found := r.program(cfg)
	exe := found.exe
	if exe == "" {
		return apptainer{}, &terminal.MissingError{Reason: "Neither apptainer nor singularity is on your PATH. Install Apptainer from " + installURL +
			", or Singularity, so its program is on your PATH."}
	}
	captured, err := found.capture(ctx, 10*time.Second, "version")
	switch {
	case errors.Is(err, terminal.ErrTimedOut):
		return apptainer{}, fmt.Errorf("`%s version` got no answer within 10 seconds.", filepath.Base(exe))
	case errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist):
		return apptainer{}, fmt.Errorf("The %s program could not be run.", filepath.Base(exe))
	case err != nil:
		return apptainer{}, fmt.Errorf("`%s version` could not run: %w", filepath.Base(exe), err)
	case captured.Code != 0:
		return apptainer{}, fmt.Errorf("`%s version` failed with exit code %d: %s", filepath.Base(exe), captured.Code,
			strs.Head(strings.TrimSpace(captured.Stderr), 200))
	}
	return found, nil
}

// The program found, or where to install it. And why the backend can't run as check says it, from the same look for the program
func (r *registrant) doctor(cfg *config.Config, _ string, recent bool) ([]terminal.Check, error) {
	found := r.program(cfg)
	if found.exe == "" {
		return []terminal.Check{{Label: "Apptainer", State: "Not installed", Detail: "Neither apptainer nor singularity is on your PATH.",
			Fix: "Install Apptainer from " + installURL + "."}}, notInstalled(cfg)
	}
	return []terminal.Check{{OK: true, Label: "Apptainer", State: "Installed", Detail: "Found " + found.exe + "."}},
		broken(cfg, found.exe, r.version(found, recent))
}

// Finds the program and builds the .sif image instances start from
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
	// The image as the settings write it while it is the one they give, otherwise the .sif made of it
	if image == used {
		image = shown
	}
	say("The sandbox image " + image + " is ready.")
	return nil
}

// Removes what instances of this run left in their scratch folders, persistent overlays included, as icebath stops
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
