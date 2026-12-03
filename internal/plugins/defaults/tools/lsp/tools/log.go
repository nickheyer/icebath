package tools

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Keys each kind of announcement keeps before it starts over
const announceCap = 512

// Kinds of announcement said once at their level, at debug after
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

// What the log was told once already, by kind and by server and root or file
type announcer struct {
	mu     sync.Mutex
	said   [announceKinds]map[[2]string]bool
	warned map[string]bool
}

func (m *Manager) logf(level zerolog.Level, format string, args ...any) {
	log.WithLevel(level).Msgf(format, args...)
}

// Logs a warning the first time its key comes in this process
func (m *Manager) warnOnce(key, message string) {
	m.announce.mu.Lock()
	seen := m.announce.warned[key]
	m.announce.warned[key] = true
	m.announce.mu.Unlock()
	if !seen {
		m.logf(zerolog.WarnLevel, "%s", message)
	}
}

// Forgets that the warning of the key was said, so it is said again the next time it comes, as once the server it is about is renamed or
// removed
func (m *Manager) unwarn(key string) {
	m.announce.mu.Lock()
	defer m.announce.mu.Unlock()
	delete(m.announce.warned, key)
}

func (m *Manager) emit(server string, level zerolog.Level, message string) {
	m.logf(level, "lsp[%s] %s", server, message)
}

// once reports true the first time the kind's key comes, and false after.
func (m *Manager) once(kind int, key [2]string) bool {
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

// Says first at the level the first time the key comes, repeat at debug after
func (m *Manager) emitOnce(kind int, key [2]string, server string, level zerolog.Level, first, repeat string) {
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

func (m *Manager) logClean(server, path string) {
	m.emit(server, zerolog.DebugLevel, "clean ("+fsx.Tilde(path)+")")
}

func (m *Manager) logDisabled(server, path, reason string) {
	m.emit(server, zerolog.DebugLevel, "skipped: "+reason+" ("+fsx.Tilde(path)+")")
}

func (m *Manager) logActive(server, root string) {
	m.emitOnce(announceActive, [2]string{server, root}, server, zerolog.InfoLevel, "active for "+root, "reused client for "+root)
}

func (m *Manager) logDiagnostics(server, path string, count int) {
	m.emit(server, zerolog.InfoLevel, fmt.Sprintf("%d diags (%s)", count, fsx.Tilde(path)))
}

func (m *Manager) logNoRoot(server, path string) {
	message := "no project root for " + fsx.Tilde(path)
	m.emitOnce(announceNoRoot, [2]string{server, path}, server, zerolog.InfoLevel, message, message)
}

func (m *Manager) logUnavailable(server string) {
	m.emitOnce(announceUnavailable, [2]string{server, server}, server, zerolog.WarnLevel, "server unavailable: "+server+
		" not found (install it in /lsp, or set its command there)", "server still unavailable: "+server)
}

func (m *Manager) logTimeout(server, path, kind string) {
	m.emit(server, zerolog.WarnLevel, kind+" timed out for "+fsx.Tilde(path))
}

func (m *Manager) logSpawnFailed(server, root string, err error) {
	m.emit(server, zerolog.WarnLevel, "spawn/initialize failed for "+root+": "+err.Error())
}

// A file skipped on a root marked broken, with when the root is tried again
func (m *Manager) logSkippedBroken(server, root, path string, retryIn float64, retries bool) {
	until := "no diagnostics for this root until restart"
	if retries {
		until = fmt.Sprintf("retry in %.0fs", retryIn)
	}
	m.emitOnce(announceSkipped, [2]string{server, root}, server, zerolog.InfoLevel, "skipping "+fsx.Tilde(path)+": "+root+
		" marked broken after an earlier failure ("+until+")", "skipping "+fsx.Tilde(path)+": "+root+" marked broken")
}

func (m *Manager) logExcluded(server, root, path string, invalid bool) {
	why := "matches Skipped in /lsp"
	if invalid {
		why = "as Skipped in /lsp is not a list of folders"
	}
	m.emitOnce(announceExcluded, [2]string{server, root}, server, zerolog.InfoLevel, "skipping "+fsx.Tilde(path)+": "+root+" "+why,
		"skipping "+fsx.Tilde(path)+": "+root+" excluded")
}

func (m *Manager) logUntrusted(server, root, path string) {
	m.emitOnce(announceUntrusted, [2]string{server, root}, server, zerolog.InfoLevel, "skipped: untrusted workspace "+root+" ("+fsx.Tilde(path)+
		"). Trust in /lsp lets this server run there", "skipped: untrusted workspace "+root)
}

// Forgets the active announcements of clients that are gone, so a respawn says so again, and names them
func (m *Manager) forget(clients []*client) string {
	m.announce.mu.Lock()
	defer m.announce.mu.Unlock()
	parts := make([]string, len(clients))
	for i, c := range clients {
		delete(m.announce.said[announceActive], [2]string{c.server, c.root})
		parts[i] = c.server + " (" + c.root + ")"
	}
	return strings.Join(parts, ", ")
}

func (m *Manager) logReaped(clients []*client, idle time.Duration) {
	m.emit("reaper", zerolog.InfoLevel, fmt.Sprintf("reaped %s after %s: %s", strs.Count(len(clients), "idle client"), strs.Span(idle), m.forget(clients)))
}

func (m *Manager) logReleased(clients []*client, reason string) {
	m.emit("reaper", zerolog.InfoLevel, fmt.Sprintf("released %s (%s): %s", strs.Count(len(clients), "client"), reason, m.forget(clients)))
}
