package server

import (
	"github.com/rs/zerolog/log"

	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Takes up the processes orphaned below this server and reaps them as they end: the first process of its container does from its start,
// any other makes itself the reaper of its descendants where the system lets a process ask for them, on Linux
func (s *Server) Adopt() {
	as, err := proc.Adopt()
	switch {
	case err != nil:
		log.Warn().Err(err).Msg("The server takes up no process orphaned below it, so the system's first process reaps them")
	case as == proc.First:
		log.Info().Msg("icebath is the first process of its container: it reaps every process orphaned in it and ends those left as it stops")
	case as == proc.Adopting:
		log.Info().Msg("icebath reaps the processes orphaned below it")
	}
}

// Ends the processes left of this one once every feature stopped what it owns: the first process of a container every other process of
// it, a server below the init of a container the processes orphaned below it, each told to end and killed once Processes stop passed.
// Outside a container what it took up is handed on as it ends, as what icebath started there may be meant to outlive it
func (s *Server) End() error {
	as, _ := proc.Adopted()
	if as == proc.Unadopted || as == proc.Adopting && !proc.Contained() {
		return nil
	}
	if ended := proc.Sweep(s.config.GetDuration(serverconfig.KillGrace)); ended > 0 {
		log.Info().Int("processes", ended).Msg("icebath told the processes left to end as it stopped")
	}
	return nil
}
