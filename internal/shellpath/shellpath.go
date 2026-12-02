// Package shellpath is what a person types in the shells of this computer: the command icebath and the shell commands of the profiles on
// the PATH of every shell they use, with the completions of icebath, looked at and put right from inside the program; and what an install
// script leaves the program to finish the first time it starts, the completions and the programs its features use
package shellpath

import (
	"context"
	"path/filepath"
	"strings"
	"sync"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/packages"
	"github.com/nickheyer/icebath/v2/internal/power"
	shellpathconfig "github.com/nickheyer/icebath/v2/internal/shellpath/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Parts of icebath that settle what an install owes at the first start after it, as the record of the settings folder names them
const (
	// The completions of the person's shells
	partCommands = "commands"
	// The programs the features use, those the person left out at the install removed
	partPrograms = "programs"
)

// The shells of the person as icebath sets them up, and what the first start after an install finishes
type ShellPath struct {
	config   *config.Config
	packages *packages.Packages

	mu sync.Mutex
	// Tells the person on a profile something once, nil until Telling names how
	tell func(profile, text string)
	// What the first start after an install does now, empty when nothing
	settling string
	// Changes to the shells made in this process one at a time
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

// Names how the person is told what the first start after an install did, in the sessions of the profile in use
func (s *ShellPath) Telling(tell func(profile, text string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tell = tell
}

// Starts what the first start after an install owes in the background, once the settings are read: the completions of the person's
// shells, then the programs the features use, as alpha's installer got them ready, once On battery lets downloads run. A container image
// carries its own and is owed neither; a source checkout and a build given out by a developer get their programs as features first need
// them
func (s *ShellPath) Start() {
	in := install.Current()
	if in.Method == install.Image {
		return
	}
	commands := in.Owed(s.config.Dir(), partCommands)
	programs := in.Method != install.Checkout && in.Method != install.Pinned && in.Owed(s.config.Dir(), partPrograms)
	if !commands && !programs {
		return
	}
	s.group.Go(func() { s.settle(s.ctx, in, commands, programs) })
}

// Stops what the first start does, waiting for it; what it did not finish is owed again at the next start
func (s *ShellPath) Close() error {
	s.cancel()
	s.group.Wait()
	return nil
}

// What the first start after an install does now, empty when it does nothing
func (s *ShellPath) Settling() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settling
}

// Says what the first start does now, empty once it is done
func (s *ShellPath) doing(what string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settling = what
}

// Settles what the install owes this settings folder, one process of the install at a time: another one doing it leaves it to that one
func (s *ShellPath) settle(ctx context.Context, in install.Install, commands, programs bool) {
	release, free, err := fsx.TryLock(filepath.Join(install.Cache(), "installs", in.ID, "settle.lock"))
	if err != nil || !free {
		return
	}
	defer release()
	defer s.doing("")
	cfg := s.config
	var said []string
	if commands {
		s.doing("Writing the completions of your shells")
		written, err := s.complete(ctx, in)
		switch {
		case err != nil:
			log.Warn().Err(err).Msg("The completions of the shells could not be written at the first start after the install")
			said = append(said, "The completions of your shells could not be written: "+strs.Lower(strings.TrimSuffix(err.Error(), "."))+
				". /path writes them again.")
		case len(written) > 0:
			said = append(said, "icebath wrote its completions for "+strs.And(written)+": a new shell completes it as you press tab.")
		}
		if err == nil && ctx.Err() == nil {
			if err := in.Settle(ctx, cfg.Dir(), partCommands); err != nil {
				log.Warn().Err(err).Msg("The record of what the first start settled could not be written")
			}
		}
	}
	// The programs are fetched with nobody asking, so they wait for the computer to be plugged in as On battery says of downloads, the
	// person told meanwhile what the first start did already
	if programs && ctx.Err() == nil && power.Holds(cfg, power.Downloads) != "" {
		s.doing("Waiting for the computer to be plugged in to install the programs the features of icebath use")
		s.told(said)
		said = nil
	}
	if programs && ctx.Err() == nil && power.Wait(ctx, cfg, power.Downloads, "The programs the features of icebath use") == nil {
		s.doing("Installing the programs the features of icebath use")
		ok, err := s.provide(ctx, in)
		switch {
		case ctx.Err() != nil:
		case err != nil:
			log.Warn().Err(err).Msg("The programs could not be installed at the first start after the install")
			said = append(said, "The programs the features of icebath use could not be installed: "+strs.Lower(strings.TrimSuffix(err.Error(), "."))+
				". They install when a feature first needs them, or now from /programs.")
		case !ok:
			said = append(said, "Some programs the features of icebath use could not be installed. /programs shows which, and installs them again.")
		default:
			said = append(said, "icebath installed the programs its features use. /programs lists them.")
		}
		if ctx.Err() == nil {
			if err := in.Settle(ctx, cfg.Dir(), partPrograms); err != nil {
				log.Warn().Err(err).Msg("The record of what the first start settled could not be written")
			}
		}
	}
	if ctx.Err() == nil {
		s.told(said)
	}
}

// Tells the person on the profile in use what the first start did, when it did something worth saying
func (s *ShellPath) told(said []string) {
	if len(said) == 0 {
		return
	}
	s.mu.Lock()
	tell := s.tell
	s.mu.Unlock()
	if tell != nil {
		tell(s.config.Profile(), strings.Join(said, " "))
	}
}

// The programs the install asked for: those the person left out at the install removed from the profile in use, so its installs skip
// them, then the programs icebath needs and those it installs by default, as alpha's install did before the first start; whether all of
// them installed
func (s *ShellPath) provide(ctx context.Context, in install.Install) (bool, error) {
	cfg := s.config
	r := logged{}
	ok := true
	if len(in.Stamp.Without) > 0 {
		removed, err := s.packages.Remove(ctx, cfg, in.Stamp.Without, r)
		if err != nil {
			return false, err
		}
		ok = removed
	}
	installed, err := s.packages.Install(ctx, cfg, packages.InstallArgs{}, r)
	if err != nil {
		return false, err
	}
	return ok && installed, nil
}

// Reporter of the package manager that writes its lines to the log of the process, for the first start that nobody watches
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
