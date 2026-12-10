// Package shellpath inspects and configures shell PATH entries, launchers,
// profile commands, completions, and post-install startup tasks.
package shellpath

import (
	"context"
	"path/filepath"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/packages"
	shellpathconfig "github.com/nickheyer/icebath/v2/internal/shellpath/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// Post-install task identifiers recorded in the install completion log.
const (
	// partPrograms removes excluded install programs from the profile.
	partPrograms = "programs"
)

// ShellPath manages shell PATH inspection, repair, and first-start post-install tasks.
type ShellPath struct {
	config   *config.Config
	packages *packages.Packages

	mu sync.Mutex
	// tell delivers a one-time notice to sessions in the active profile.
	tell func(profile, text string)
	// settling describes the active first-start task, or empty when idle.
	settling string
	// changing serializes shell configuration writes in this process.
	changing sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	group  sync.WaitGroup
}

func New(cfg *config.Config, pk *packages.Packages) *ShellPath {
	shellpathconfig.Register(cfg)
	s := &ShellPath{config: cfg, packages: pk}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	return s
}

// Telling registers a callback to notify the active profile after first-start tasks complete.
func (s *ShellPath) Telling(tell func(profile, text string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tell = tell
}

// Start runs pending post-install profile cleanup in the background.
// Shell rc files and completions are never modified automatically at startup; they change only via /path.
func (s *ShellPath) Start() {
	in := install.Current()
	if in.Method == install.Image {
		return
	}
	programs := in.Method != install.Checkout && in.Method != install.Pinned && in.Owed(s.config.Dir(), partPrograms)
	if !programs {
		return
	}
	s.group.Go(func() { s.settle(s.ctx, in, programs) })
}

// Close cancels pending post-install tasks and waits for them to finish.
func (s *ShellPath) Close() error {
	s.cancel()
	s.group.Wait()
	return nil
}

// Settling returns the description of the active first-start task, or "" when idle.
func (s *ShellPath) Settling() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settling
}

// doing sets the active first-start status text.
func (s *ShellPath) doing(what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settling = what
}

// settle runs pending post-install tasks for this configuration directory under an install lock.
func (s *ShellPath) settle(ctx context.Context, in install.Install, programs bool) {
	release, free, err := fsx.TryLock(filepath.Join(install.Cache(), "installs", in.ID, "settle.lock"))
	if err != nil || !free {
		return
	}
	defer release()
	defer s.doing("")
	cfg := s.config
	// First startup never downloads programs or edits shell rc files; features install tools on demand.
	if programs && ctx.Err() == nil {
		if err := s.leaveOut(ctx, in); err != nil {
			log.Warn().Err(err).Msg("Failed to remove excluded install programs from profile")
		} else if err := in.Settle(ctx, cfg.Dir(), partPrograms); err != nil {
			log.Warn().Err(err).Msg("Failed to record first-start completion")
		}
	}
}

// leaveOut removes programs excluded during installation from the profile.
func (s *ShellPath) leaveOut(ctx context.Context, in install.Install) error {
	if len(in.Stamp.Without) == 0 {
		return nil
	}
	_, err := s.packages.Remove(ctx, s.config, in.Stamp.Without, logged{})
	return err
}

// logged forwards package manager output from background first-start tasks to the logger.
type logged struct{}

func (logged) Line(text string, tone packages.Tone) {
	if tone == packages.ToneBad || tone == packages.ToneWarn {
		log.Warn().Msg(text)
		return
	}
	log.Info().Msg(text)
}

func (logged) Status(string) {}

func (logged) Terminal() (bool, int) { return false, 0 }
