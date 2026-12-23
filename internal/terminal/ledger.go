package terminal

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/running"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// SpawnEnv stamps long-lived child processes with the spawner's key and purpose.
const SpawnEnv = "ICEBATH_SPAWN"

const spawnTagVersion = "v2"

// Process record tracking long-lived child processes, populated by main.go.
var self atomic.Pointer[running.Self]

// Running attaches the process record used to track long-lived children.
func (t *Terminal) Running(s *running.Self) {
	self.Store(s)
}

// SpawnTag formats the SpawnEnv value for a child with purpose.
func SpawnTag(purpose string) string {
	return strings.Join([]string{spawnTagVersion, self.Load().Key(), purpose}, ":")
}

// SpawnedBy returns the spawning icebath process key from SpawnEnv, or empty if absent.
func SpawnedBy() string {
	parts := strings.Split(os.Getenv(SpawnEnv), ":")
	if len(parts) != 3 || parts[0] != spawnTagVersion {
		return ""
	}
	return parts[1]
}

// bootID returns the host boot ID on Linux, or empty if unavailable.
func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// RegisterChild adds a started child process to the active process record and prunes dead entries.
func RegisterChild(cfg *config.Config, pid int, purpose string) {
	s := self.Load()
	if pid <= 0 || s == nil {
		return
	}
	start, ok := StartTime(pid)
	if !ok {
		return
	}
	child := running.Child{PID: pid, Started: time.Now(), Start: start, Boot: bootID(), Purpose: purpose, Profile: cfg.Profile(),
		Spawner: s.Key()}
	if argv := cmdline(pid); len(argv) > 0 {
		child.Argv = strings.Join(argv, " ")
	}
	err := s.Update(func(p *running.Process) {
		p.Children = append(slices.DeleteFunc(p.Children, func(c running.Child) bool { return c.PID == pid || !ChildRunning(c) }), child)
	})
	if err != nil {
		log.Debug().Err(err).Msg("Failed to record child process")
	}
}

// UnregisterChild removes an exited child process from the active process record and prunes dead entries.
func UnregisterChild(pid int) {
	s := self.Load()
	if pid <= 0 || s == nil {
		return
	}
	err := s.Update(func(p *running.Process) {
		p.Children = slices.DeleteFunc(p.Children, func(c running.Child) bool { return c.PID == pid || !ChildRunning(c) })
	})
	if err != nil {
		log.Debug().Err(err).Msg("Failed to remove child process record")
	}
}

// cmdline returns a host PID's argument list via /proc or ps, or nil on failure.
func cmdline(pid int) []string {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		out, err := proc.Helper(context.Background(), nil, "ps", "-o", "args=", "-p", strconv.Itoa(pid)).Output()
		if err != nil {
			return nil
		}
		return strings.Fields(string(out))
	}
	var argv []string
	for _, word := range bytes.Split(bytes.TrimRight(data, "\x00"), []byte{0}) {
		argv = append(argv, string(word))
	}
	return argv
}

// ChildRunning reports whether c is still running with its recorded start time and boot ID, the same check running.Orphaned and the
// orphan adoption make.
func ChildRunning(c running.Child) bool {
	return c.Runs()
}

// Children returns all live child processes recorded under cfg's config directory, including orphans.
func Children(cfg *config.Config) []running.Child {
	var out []running.Child
	for _, p := range running.List(cfg.Dir()) {
		for _, c := range p.Children {
			if ChildRunning(c) {
				out = append(out, c)
			}
		}
	}
	if err := running.PruneOrphans(cfg.Dir(), ChildRunning); err != nil {
		log.Debug().Err(err).Msg("Failed to prune exited child processes")
	}
	return append(out, running.Orphans(cfg.Dir())...)
}

// Outliving reports whether any child process started by icebath is still running under cfg's config directory. It writes nothing, so
// the logs upkeep can ask on every wake: running.Orphaned skips orphans that ended and leaves pruning them to adoption and Children.
func Outliving(cfg *config.Config) bool {
	if s := self.Load(); s != nil {
		for _, child := range s.Process().Children {
			if ChildRunning(child) {
				return true
			}
		}
	}
	return running.Orphaned(cfg.Dir())
}
