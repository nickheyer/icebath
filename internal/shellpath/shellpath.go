// Package shellpath audits and repairs how shells on the server's computer find the icebath program and the profile launchers, and
// runs, once per install, the work the installer leaves to the server, such as leaving out the programs it was told to skip.
package shellpath

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/packages"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// The tasks the server runs once per install and settings folder, by their names in settled.json.
const (
	// partPrograms removes the programs the installer was told to leave out from the active profile.
	partPrograms = "programs"
)

// leaving is what Settling says while the programs left out at install are removed.
const leaving = "Removing the programs left out at install"

// ShellPath audits and repairs the shell path on the server's computer and runs the tasks an install leaves to the server.
type ShellPath struct {
	config   *config.Config
	packages *packages.Packages

	mu sync.Mutex
	// tell sends a notice to a profile's clients, or to every client when the profile is ""
	tell func(profile, text string)
	// settling is the server's work once after an install, or "" while nothing runs
	settling string
	// changing lets one SetUp at a time write in this process
	changing sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

// New returns the shell path for cfg's settings folder. pk is the program store the tasks after an install change, or nil.
func New(cfg *config.Config, pk *packages.Packages) *ShellPath {
	s := &ShellPath{config: cfg, packages: pk}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

// Telling sets where the tasks after an install report what they did.
func (s *ShellPath) Telling(tell func(profile, text string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tell = tell
}

// told sends text to profile's clients once Telling set where to.
func (s *ShellPath) told(profile, text string) {
	s.mu.Lock()
	tell := s.tell
	s.mu.Unlock()
	if tell != nil {
		tell(profile, text)
	}
}

// Start runs, in the background, the tasks the running icebath program's install still owes this settings folder. A program with an
// embedded icebath server owes it nothing. Starting never changes shell startup files: only SetUp does.
func (s *ShellPath) Start() {
	if !install.Standalone() {
		return
	}
	s.group.Go(func() { s.settle(s.ctx, install.Of(s.ctx, install.Program())) })
}

// Close stops the tasks after an install and waits for them to end.
func (s *ShellPath) Close() error {
	s.cancel()
	s.group.Wait()
	return nil
}

// Settling returns the server's work once after an install, or "" while nothing runs.
func (s *ShellPath) Settling() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settling
}

// doing sets what Settling returns.
func (s *ShellPath) doing(what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settling = what
}

// settle runs the tasks the install in still owes the settings folder. One install's servers take turns, and each task runs once per
// install and settings folder: settled.json records it as done.
func (s *ShellPath) settle(ctx context.Context, in install.Install) {
	switch in.Method {
	case install.Image, install.Checkout, install.Pinned:
		return
	}
	dir := s.config.Dir()
	if ctx.Err() != nil || !in.Owed(dir, partPrograms) {
		return
	}
	release, err := fsx.Lock(ctx, filepath.Join(install.Cache(), "installs", in.ID, "settle.lock"), -1)
	if err != nil {
		if ctx.Err() == nil {
			log.Warn().Err(err).Msg("Could not take the lock for the tasks after an install")
		}
		return
	}
	defer release()
	// Another server for this settings folder, such as one taking it over, may have finished the task during the wait.
	if !in.Owed(dir, partPrograms) {
		return
	}
	s.doing(leaving)
	defer s.doing("")
	gone, err := s.leaveOut(ctx, in)
	if err != nil {
		log.Warn().Err(err).Msg("Could not remove the programs left out at install from the profile")
		return
	}
	if err := in.Settle(ctx, dir, partPrograms); err != nil {
		log.Warn().Err(err).Msg("Could not record that the programs left out at install were removed")
	}
	if len(gone) > 0 {
		s.told(s.config.Profile(), "Removed programs left out at install: "+strs.And(gone)+".")
	}
}

// leaveOut removes the programs the installer was told to leave out from the active profile, so no feature installs them on demand,
// and returns the names the profile used before and uses no more.
func (s *ShellPath) leaveOut(ctx context.Context, in install.Install) ([]string, error) {
	if len(in.Stamp.Without) == 0 || s.packages == nil {
		return nil, nil
	}
	before := s.used()
	if _, err := s.packages.Remove(ctx, s.config, in.Stamp.Without, logged{}); err != nil {
		return nil, err
	}
	after := s.used()
	var gone []string
	for _, name := range strs.Unique(in.Stamp.Without) {
		if before[name] && !after[name] {
			gone = append(gone, name)
		}
	}
	return gone, nil
}

// used returns the programs and Python sets the active profile uses, by name. An unreadable store gives an empty map.
func (s *ShellPath) used() map[string]bool {
	out := map[string]bool{}
	listed, err := s.packages.List(s.config)
	if err != nil {
		log.Debug().Err(err).Msg("Could not list the profile's programs")
		return out
	}
	for _, p := range listed {
		if p.Used {
			out[p.Name] = true
		}
	}
	return out
}

// logged sends the program store's lines during the tasks after an install to the log.
type logged struct{}

func (logged) Line(text string, tone packages.Tone) {
	if tone == packages.ToneBad || tone == packages.ToneWarn {
		log.Warn().Msg(text)
		return
	}
	log.Info().Msg(text)
}

func (logged) Status(string) {}

func (logged) Live() bool { return false }
