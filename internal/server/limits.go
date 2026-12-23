package server

import (
	"github.com/rs/zerolog/log"

	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
)

// Limits records the OS open-file and glibc arena limits applied at startup.
type Limits struct {
	// Effective and hard open-file limits (-1 if unlimited or unavailable on this OS).
	Files, FilesMost int64
	// Requested open-file limit (0 if unset) and the initial limit before startup.
	FilesAsked, FilesBefore int64
	// Reason the requested open-file limit could not be applied, or empty if satisfied.
	FilesWhy string
	// Whether glibc is loaded and the effective arena cap (0 if uncapped).
	Glibc  bool
	Arenas int
	// Source of the arena cap ("Memory arenas" or "MALLOC_ARENA_MAX").
	ArenasBy string
	// Reason the requested arena cap could not be applied, or empty if satisfied.
	ArenasWhy string
}

// Arena cap sources.
const (
	bySetting  = "Memory arenas"
	byVariable = "MALLOC_ARENA_MAX"
)

// Limit applies the configured Open files and Memory arenas limits once at startup and logs any warnings.
func (s *Server) Limit() {
	limits := Limits{FilesAsked: int64(max(s.config.GetInt(serverconfig.OpenFiles), 0))}
	limits.FilesBefore, limits.FilesMost = openFiles()
	limits.Files = limits.FilesBefore
	if limits.FilesAsked > 0 {
		limits.Files, limits.FilesMost, limits.FilesWhy = raiseFiles(limits.FilesAsked)
	}
	capArenas(max(s.config.GetInt(serverconfig.Arenas), 0), &limits)
	s.mu.Lock()
	s.limits, s.limited = limits, true
	s.mu.Unlock()
	if limits.FilesWhy != "" {
		log.Warn().Int64("asked", limits.FilesAsked).Int64("open_files", limits.Files).Msg(limits.FilesWhy)
	}
	if limits.ArenasWhy != "" {
		log.Warn().Msg(limits.ArenasWhy)
	}
	if limits.Arenas > 0 {
		log.Debug().Int("arenas", limits.Arenas).Str("by", limits.ArenasBy).Msg("Configured glibc allocator arena cap")
	}
}

// Limits returns the startup resource limits recorded by Limit. Before Limit runs, and in a program that runs an icebath server in its
// own process, which never calls it, it returns the open-file limits the process has now, read without changing them, and nothing
// requested.
func (s *Server) Limits() Limits {
	s.mu.Lock()
	limits, limited := s.limits, s.limited
	s.mu.Unlock()
	if !limited {
		limits.FilesBefore, limits.FilesMost = openFiles()
		limits.Files = limits.FilesBefore
	}
	return limits
}
