package profile

import (
	"os"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Service account name in the icebath container image; its home directory is the data volume.
const imageAccount = "icebath"

// Default files directory in the container image, copied into a fresh data volume on first boot.
const imageDefaults = "/opt/icebath/defaults"

// Environment variables configuring the container image account UID/GID (standard icebath vars, then NAS PUID/PGID).
var (
	uidVariables = []string{"ICEBATH_UID", "PUID"}
	gidVariables = []string{"ICEBATH_GID", "PGID"}
)

// Valid UID/GID range for container image account remapping.
const (
	leastID = 1
	mostID  = 65534
)

// Boot records the container environment and initialization results at startup.
type Boot struct {
	// True when running from the icebath container image.
	Marked bool
	// Started as root, and staying root per server.StayRoot.
	Root, Stays bool
	// True for the container entrypoint or server process responsible for initializing the volume.
	Prepares bool
	// Image account details after startup remapping and runtime directory setup, or zero if missing.
	Account server.Account
	// Requested UID/GID from environment variables (0 if unset).
	UID, GID int
	// Path to container image default files.
	Defaults string
	// Startup timestamp, and the PID 1 start tick with the host boot ID to distinguish container restarts.
	At    time.Time
	First string
	// User-facing descriptions of actions taken and any problems encountered during boot.
	Done     []string
	Problems []Problem
	// Original UID/GID before startup remapping.
	before server.Account
}

// Problem describes a non-fatal startup issue with a stable key across restarts.
type Problem struct {
	Key  string
	Text string
}

// did records a completed startup action and logs it.
func (b *Boot) did(text string) {
	b.Done = append(b.Done, text)
	log.Info().Msg(text)
}

// problem records a startup warning under key and logs it.
func (b *Boot) problem(key, text string) {
	b.Problems = append(b.Problems, Problem{Key: key, Text: text})
	log.Warn().Msg(text)
}

// imaged reports whether this process is running from the icebath container image.
func imaged() bool {
	marker, marked, err := install.Marker()
	if !marked {
		return false
	}
	if err != nil {
		return true
	}
	exe, _ := os.Executable()
	return marker.Describes(fsx.Resolved(exe))
}

// Boot returns the container startup state for this process, or zero outside the container image.
func (p *Profiles) Boot() Boot {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.boot
}

// Keep records what the process found out about the account it runs as for a server that prepares and switches nothing, such as one a
// program runs in its own process, so its doctor check and status report tell the container facts as Hand records them.
func (p *Profiles) Keep(boot Boot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.boot = boot
}
