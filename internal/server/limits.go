package server

import (
	"github.com/rs/zerolog/log"

	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
)

// What the system lets this process have of what Open files and Memory arenas ask, as Limit left it
type Limits struct {
	// Files and connections the process may hold open at once, and the most it may raise that to; -1 where the system sets no bound or
	// says none, as Windows
	Files, FilesMost int64
	// Files Open files asks for, zero for none, and those the process started with
	FilesAsked, FilesBefore int64
	// Why the files could not be raised to what was asked, in a sentence; empty when they were or nothing was asked
	FilesWhy string
	// The process holds the allocator of glibc, which the C code it runs takes its memory from, and the most arenas that allocator makes as
	// it was capped, zero where it was not
	Glibc  bool
	Arenas int
	// What gave the cap: the setting, or MALLOC_ARENA_MAX
	ArenasBy string
	// Why the arenas were not capped as asked, in a sentence; empty when they were or nothing was asked
	ArenasWhy string
}

// What gave the cap on arenas
const (
	bySetting  = "Memory arenas"
	byVariable = "MALLOC_ARENA_MAX"
)

// Asks the system once for what Open files and Memory arenas set, as the process starts and before the features open their stores: the
// files the process may hold open raised toward the setting, the most they may be with them where the process may raise that, as root
// may, and the arenas of the allocator of glibc capped. What came of it is kept for Limits, and what fell short is said in the log
func (s *Server) Limit() {
	limits := Limits{FilesAsked: int64(max(s.config.GetInt(serverconfig.OpenFiles), 0))}
	limits.FilesBefore, limits.FilesMost = openFiles()
	limits.Files = limits.FilesBefore
	if limits.FilesAsked > 0 {
		limits.Files, limits.FilesMost, limits.FilesWhy = raiseFiles(limits.FilesAsked)
	}
	capArenas(max(s.config.GetInt(serverconfig.Arenas), 0), &limits)
	s.mu.Lock()
	s.limits = limits
	s.mu.Unlock()
	if limits.FilesWhy != "" {
		log.Warn().Int64("asked", limits.FilesAsked).Int64("open_files", limits.Files).Msg(limits.FilesWhy)
	}
	if limits.ArenasWhy != "" {
		log.Warn().Msg(limits.ArenasWhy)
	}
	if limits.Arenas > 0 {
		log.Debug().Int("arenas", limits.Arenas).Str("by", limits.ArenasBy).Msg("The arenas of the allocator of glibc are capped")
	}
}

// What the system lets this process have of what the settings ask, as Limit left it; the zero Limits before it ran
func (s *Server) Limits() Limits {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.limits
}
