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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/running"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Variable a process stamps on each long-lived child it owns, naming the key of its own record and the child's purpose
const SpawnEnv = "ICEBATH_SPAWN"

const spawnTagVersion = "v2"

// This process's record, which keeps the long-lived children it starts. nil until main.go hands it over
var self atomic.Pointer[running.Self]

// Has the long-lived children of this process kept in its record from now on
func (t *Terminal) Running(s *running.Self) {
	self.Store(s)
}

// Tag a long-lived child of this process is stamped with, under SpawnEnv
func SpawnTag(purpose string) string {
	return strings.Join([]string{spawnTagVersion, self.Load().Key(), purpose}, ":")
}

// Key of the icebath process that started this one, read from the tag it was given. Empty when no icebath process started it
func SpawnedBy() string {
	parts := strings.Split(os.Getenv(SpawnEnv), ":")
	if len(parts) != 3 || parts[0] != spawnTagVersion {
		return ""
	}
	return parts[1]
}

// Boot of this computer, empty where the system names none
func bootID() string {
	data, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// Adds a child this process just started to its record, dropping children that have ended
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
		child.Argv = strings.Join(argv[:min(len(argv), 10)], " ")
	}
	err := s.Update(func(p *running.Process) {
		p.Children = append(slices.DeleteFunc(p.Children, func(c running.Child) bool { return c.PID == pid || !ChildRunning(c) }), child)
	})
	if err != nil {
		log.Debug().Err(err).Msg("A child could not be added to this process's record")
	}
}

// Command line of a process of this machine, from /proc or else ps. nil when it can't be read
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

// Whether the child still runs as the program recorded, proven by its start time and the boot it started in
func ChildRunning(c running.Child) bool {
	if c.PID <= 0 || c.Start == 0 || !alive(c.PID) {
		return false
	}
	if c.Boot != "" && c.Boot != bootID() {
		return false
	}
	current, ok := StartTime(c.PID)
	return ok && current == c.Start
}

// Long-lived programs started by icebath processes of the settings folder that still run, including those whose process ended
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
		log.Debug().Err(err).Msg("The programs of ended icebath processes could not be pruned")
	}
	return append(out, running.Orphans(cfg.Dir())...)
}

// Whether a long-lived program an icebath process started may still run and write a log of its own: one this process started that still
// runs, otherwise one the settings folder keeps of an icebath that ended. One look at the size of the file of those while this process runs
// none, as each other icebath answers for the programs it started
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
