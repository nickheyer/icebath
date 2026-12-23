package tools

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	lspconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/lsp/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum entries per announcement category before resetting.
const announceCap = 512

// Announcement categories logged once at their primary level and at debug afterward.
const (
	announceActive = iota
	announceUnavailable
	announceNoRoot
	announceSkipped
	announceExcluded
	announceUntrusted
	announceOffer
	announceKinds
)

// announcer deduplicates repeated log warnings and status announcements.
type announcer struct {
	mu     sync.Mutex
	said   [announceKinds]map[[2]string]bool
	warned map[string]bool
}

func (m *Servers) logf(level zerolog.Level, format string, args ...any) {
	log.WithLevel(level).Msgf(format, args...)
}

// warnOnce logs message once per key for the lifetime of the process.
func (m *Servers) warnOnce(key, message string) {
	m.announce.mu.Lock()
	seen := m.announce.warned[key]
	m.announce.warned[key] = true
	m.announce.mu.Unlock()
	if !seen {
		m.logf(zerolog.WarnLevel, "%s", message)
	}
}

// unwarn clears a recorded warning key so it can be logged again.
func (m *Servers) unwarn(key string) {
	m.announce.mu.Lock()
	defer m.announce.mu.Unlock()
	delete(m.announce.warned, key)
}

func (m *Servers) emit(server string, level zerolog.Level, message string) {
	m.logf(level, "lsp[%s] %s", server, message)
}

// once reports true the first time key is seen for kind, and false on subsequent calls.
func (m *Servers) once(kind int, key [2]string) bool {
	m.announce.mu.Lock()
	defer m.announce.mu.Unlock()
	bucket := m.announce.said[kind]
	if bucket[key] {
		return false
	}
	if len(bucket) >= announceCap {
		bucket = map[[2]string]bool{}
		m.announce.said[kind] = bucket
	}
	bucket[key] = true
	return true
}

// emitOnce logs first at level on the initial occurrence and repeat at debug level afterward.
func (m *Servers) emitOnce(kind int, key [2]string, server string, level zerolog.Level, first, repeat string) {
	m.announce.mu.Lock()
	bucket := m.announce.said[kind]
	isFirst := !bucket[key]
	if isFirst && len(bucket) >= announceCap {
		bucket = map[[2]string]bool{}
		m.announce.said[kind] = bucket
	}
	bucket[key] = true
	m.announce.mu.Unlock()
	if isFirst {
		m.emit(server, level, first)
	} else {
		m.emit(server, zerolog.DebugLevel, repeat)
	}
}

func (m *Servers) logClean(server, path string) {
	m.emit(server, zerolog.DebugLevel, "clean ("+fsx.Tilde(path)+")")
}

func (m *Servers) logDisabled(server, path, reason string) {
	m.emit(server, zerolog.DebugLevel, "skipped: "+reason+" ("+fsx.Tilde(path)+")")
}

func (m *Servers) logActive(server, root string) {
	m.emitOnce(announceActive, [2]string{server, root}, server, zerolog.InfoLevel, "active for "+root, "reused client for "+root)
}

func (m *Servers) logDiagnostics(server, path string, count int) {
	m.emit(server, zerolog.InfoLevel, fmt.Sprintf("%d diags (%s)", count, fsx.Tilde(path)))
}

func (m *Servers) logNoRoot(server, path string) {
	message := "no project root for " + fsx.Tilde(path)
	m.emitOnce(announceNoRoot, [2]string{server, path}, server, zerolog.InfoLevel, message, message)
}

func (m *Servers) logUnavailable(server string) {
	m.emitOnce(announceUnavailable, [2]string{server, server}, server, zerolog.WarnLevel, "server unavailable: "+server+
		" not found (install it with /lsp install "+server+", or set "+lspconfig.Servers+"."+server+"."+lspconfig.Command+")",
		"server still unavailable: "+server)
}

func (m *Servers) logTimeout(server, path, kind string) {
	m.emit(server, zerolog.WarnLevel, kind+" timed out for "+fsx.Tilde(path))
}

func (m *Servers) logSpawnFailed(server, root string, err error) {
	m.emit(server, zerolog.WarnLevel, "spawn/initialize failed for "+root+": "+err.Error())
}

// logSkippedBroken logs that checking was skipped for a root marked broken.
func (m *Servers) logSkippedBroken(server, root, path string, retryIn float64, retries bool) {
	until := "no diagnostics for this root until restart"
	if retries {
		until = fmt.Sprintf("retry in %.0fs", retryIn)
	}
	m.emitOnce(announceSkipped, [2]string{server, root}, server, zerolog.InfoLevel, "skipping "+fsx.Tilde(path)+": "+root+
		" marked broken after an earlier failure ("+until+")", "skipping "+fsx.Tilde(path)+": "+root+" marked broken")
}

func (m *Servers) logExcluded(server, root, path string, invalid bool) {
	why := "matches " + lspconfig.ExcludeRoots
	if invalid {
		why = "because " + lspconfig.ExcludeRoots + " is not a list of folders"
	}
	m.emitOnce(announceExcluded, [2]string{server, root}, server, zerolog.InfoLevel, "skipping "+fsx.Tilde(path)+": "+root+" "+why,
		"skipping "+fsx.Tilde(path)+": "+root+" excluded")
}

func (m *Servers) logUntrusted(server, root, path string) {
	m.emitOnce(announceUntrusted, [2]string{server, root}, server, zerolog.InfoLevel, "skipped: untrusted workspace "+root+" ("+fsx.Tilde(path)+
		"). /lsp trust lets this server run there", "skipped: untrusted workspace "+root)
}

// forget clears active announcements for removed clients and returns a formatted summary.
func (m *Servers) forget(clients []*client) string {
	m.announce.mu.Lock()
	defer m.announce.mu.Unlock()
	parts := make([]string, len(clients))
	for i, c := range clients {
		delete(m.announce.said[announceActive], [2]string{c.server, c.root})
		parts[i] = c.server + " (" + c.root + ")"
	}
	return strings.Join(parts, ", ")
}

func (m *Servers) logReaped(clients []*client, idle time.Duration) {
	m.emit("reaper", zerolog.InfoLevel, fmt.Sprintf("reaped %s after %s: %s", strs.Count(len(clients), "idle client"), strs.Span(idle), m.forget(clients)))
}

func (m *Servers) logReleased(clients []*client, reason string) {
	m.emit("reaper", zerolog.InfoLevel, fmt.Sprintf("released %s (%s): %s", strs.Count(len(clients), "client"), reason, m.forget(clients)))
}
