// Package power coordinates background work deferral while on battery power or in power-saver mode.
package power

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	powerconfig "github.com/lotekrelay/icebath/v2/internal/power/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
)

// Background work categories recognized by power settings.
const (
	Downloads = powerconfig.Downloads
	Indexing  = powerconfig.Indexing
	Upkeep    = powerconfig.Upkeep
)

// recheck is the polling interval while waiting for AC power or power-saver exit
const recheck = 30 * time.Second

// forgotten is the staleness threshold for recorded waiter entries
const forgotten = 2 * time.Hour

// Waiter describes a background task currently deferred due to power policy.
type Waiter struct {
	// Kind and What identify the task category and description
	Kind string `json:"kind"`
	What string `json:"what"`
	// Since and Why record when deferral started and the user-facing reason
	Since time.Time `json:"since"`
	Why   string    `json:"why"`
	// Asked records the last time the task checked in
	Asked time.Time `json:"asked"`
	// Process is the owning icebath process ID
	Process int `json:"process"`
}

// held tracks active deferred tasks in this process and the shared state directory.
var held struct {
	mu     sync.Mutex
	by     map[string]*Waiter
	folder string
}

// folder returns the per-process power-waiter state directory.
func folder(cfg *config.Config) string {
	return filepath.Join(cfg.Dir(), "cache", "power")
}

// Holds returns the reason work of kind must wait under current battery and power-saver state, or empty if allowed.
func Holds(cfg *config.Config, kind string) string {
	if !slices.Contains(cfg.GetStringSlice(powerconfig.Waits), kind) {
		return ""
	}
	b, has := proc.ReadBattery()
	if !has {
		return ""
	}
	if b.Saver && cfg.GetBool(powerconfig.Saver) {
		return "Waiting because power-saver mode is active."
	}
	if !b.Draining {
		return ""
	}
	above := cast.ToFloat64(cfg.Get(powerconfig.Above))
	if above > 0 && b.Percent >= 0 && float64(b.Percent) > above*100 {
		return ""
	}
	if b.Percent >= 0 {
		return "Running on battery at " + strconv.Itoa(b.Percent) + "%, waiting for AC power."
	}
	return "Running on battery, waiting for AC power."
}

// Held reports whether work of kind must wait and records it as a waiter.
func Held(cfg *config.Config, kind, what string) bool {
	return Waits(cfg, kind, what) != ""
}

// Waits checks Holds, records the waiter if blocked, and returns the wait reason.
func Waits(cfg *config.Config, kind, what string) string {
	why := Holds(cfg, kind)
	note(cfg, kind, what, why)
	return why
}

// Wait blocks until power policy allows work of kind to run, or returns ctx.Err() if canceled.
func Wait(ctx context.Context, cfg *config.Config, kind, what string) error {
	defer note(cfg, kind, what, "")
	for Held(cfg, kind, what) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(recheck):
		}
	}
	return nil
}

// Release removes a recorded waiter when work proceeds without waiting for AC power.
func Release(kind, what string) {
	note(nil, kind, what, "")
}

// note updates the local waiter map and writes state to disk on changes or periodic heartbeats.
func note(cfg *config.Config, kind, what, why string) {
	held.mu.Lock()
	defer held.mu.Unlock()
	changed := false
	if cfg != nil {
		next := folder(cfg)
		if held.folder != next {
			if held.folder != "" {
				os.Remove(filepath.Join(held.folder, strconv.Itoa(os.Getpid())+".json"))
			}
			held.folder = next
			changed = len(held.by) > 0
		}
	}
	key := kind + "\x00" + what
	if w, ok := held.by[key]; why == "" {
		changed = changed || ok
		delete(held.by, key)
	} else {
		if held.by == nil {
			held.by = map[string]*Waiter{}
		}
		now := time.Now()
		if !ok {
			w = &Waiter{Kind: kind, What: what, Since: now, Process: os.Getpid()}
			held.by[key] = w
		}
		changed = changed || !ok || w.Why != why || now.Sub(w.Asked) > forgotten/4
		w.Why, w.Asked = why, now
	}
	if changed {
		tell()
	}
}

// tell writes this process's active waiters to its PID file, or deletes it when empty.
func tell() {
	if held.folder == "" {
		return
	}
	path := filepath.Join(held.folder, strconv.Itoa(os.Getpid())+".json")
	if len(held.by) == 0 {
		os.Remove(path)
		return
	}
	var all []Waiter
	for _, w := range held.by {
		all = append(all, *w)
	}
	if data, err := json.Marshal(all); err == nil {
		fsx.Write(path, data, 0o600)
	}
}

// Waiting returns all active waiters across live icebath processes, oldest first, pruning dead PIDs and expired entries.
func Waiting(cfg *config.Config) []Waiter {
	held.mu.Lock()
	pruned := false
	if cfg != nil {
		next := folder(cfg)
		if held.folder != next {
			if held.folder != "" {
				os.Remove(filepath.Join(held.folder, strconv.Itoa(os.Getpid())+".json"))
			}
			held.folder = next
			pruned = len(held.by) > 0
		}
	}
	var out []Waiter
	for key, w := range held.by {
		if time.Since(w.Asked) > forgotten {
			delete(held.by, key)
			pruned = true
			continue
		}
		out = append(out, *w)
	}
	if pruned {
		tell()
	}
	held.mu.Unlock()
	dir := folder(cfg)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		pid, err := strconv.Atoi(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil || !strings.HasSuffix(entry.Name(), ".json") || pid == os.Getpid() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if proc.Gone(pid) {
			os.Remove(path)
			continue
		}
		data, err := os.ReadFile(path)
		var theirs []Waiter
		if err != nil || json.Unmarshal(data, &theirs) != nil {
			continue
		}
		alive := 0
		for _, w := range theirs {
			if time.Since(w.Asked) <= forgotten {
				out = append(out, w)
				alive++
			}
		}
		if alive == 0 {
			if info, err := os.Stat(path); err == nil && time.Since(info.ModTime()) > forgotten {
				os.Remove(path)
			}
		}
	}
	out = slices.DeleteFunc(out, func(w Waiter) bool { return Holds(cfg, w.Kind) == "" })
	slices.SortFunc(out, func(a, b Waiter) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.What, b.What)) })
	return out
}

// Title returns the display label for a power work kind.
func Title(kind string) string {
	for _, k := range powerconfig.Kinds {
		if k.Value == kind {
			return k.Title
		}
	}
	return kind
}
