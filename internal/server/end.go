package server

import (
	"github.com/rs/zerolog/log"

	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Adopt configures this process as a subreaper for orphaned descendant processes when supported.
func (s *Server) Adopt() {
	as, err := proc.Adopt()
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Failed to enable orphan process reaping; PID 1 will reap orphaned descendants")
	case as == proc.First:
		log.Info().Msg("Running as PID 1 in container, reaping orphaned processes and terminating remaining processes on shutdown")
	case as == proc.Adopting:
		log.Info().Msg("Reaping orphaned descendant processes")
	}
}

// End terminates remaining managed or orphaned child processes within the configured grace period.
// Outside a container, adopted processes are left running so intentional background processes can outlive the server.
func (s *Server) End() error {
	as, _ := proc.Adopted()
	if as == proc.Unadopted || as == proc.Adopting && !proc.Contained() {
		return nil
	}
	if ended := proc.Sweep(s.config.GetDuration(serverconfig.KillGrace)); ended > 0 {
		log.Info().Int("processes", ended).Msg("Terminated remaining processes during shutdown")
	}
	return nil
}
