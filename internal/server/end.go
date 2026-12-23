package server

import (
	"github.com/rs/zerolog/log"

	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Adopt configures this process as a subreaper for orphaned descendant processes when supported. A program that runs an icebath server
// in its own process never calls it: the reaper would collect that program's own orphans.
func (s *Server) Adopt() {
	as, err := proc.Adopt()
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("Failed to enable orphan process reaping, so PID 1 reaps orphaned descendants")
	case as == proc.First:
		log.Info().Msg("Running as PID 1 in container, reaping orphaned processes and terminating remaining processes on shutdown")
	case as == proc.Adopting:
		log.Info().Msg("Reaping orphaned descendant processes")
	}
	s.adopted.Store(err == nil && as != proc.Unadopted)
}

// Adopted reports whether Adopt made this process collect orphaned descendant processes for this server.
func (s *Server) Adopted() bool {
	return s.adopted.Load()
}

// End terminates remaining managed or orphaned child processes within the configured grace period. It sweeps only what Adopt made this
// server collect, so a server whose program never adopted sweeps nothing. Outside a container, adopted processes are left running so
// intentional background processes can outlive the server.
func (s *Server) End() error {
	as, _ := proc.Adopted()
	if !s.adopted.Load() || as == proc.Unadopted || as == proc.Adopting && !proc.Contained() {
		return nil
	}
	if ended := proc.Sweep(s.config.GetDuration(serverconfig.KillGrace)); ended > 0 {
		log.Info().Int("processes", ended).Msg("Terminated remaining processes during shutdown")
	}
	return nil
}
