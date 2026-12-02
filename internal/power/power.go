// Background work that waits while the computer runs on its battery: whether the settings hold a kind of work now and why, a wait until
// they let it go, and what waits now. Any feature asks with its settings and the kind of its work; nothing here names a feature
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

	"github.com/nickheyer/icebath/v2/internal/config"
	powerconfig "github.com/nickheyer/icebath/v2/internal/power/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// Kinds of background work, as the settings name them
const (
	Downloads = powerconfig.Downloads
	Indexing  = powerconfig.Indexing
	Upkeep    = powerconfig.Upkeep
)

// How often work that waits asks the battery again, as alpha polls it for the status line
const recheck = 30 * time.Second

// How long work held stays among what waits after it was last asked about, longer than the longest gap of a feature that asks again
// every so often
const forgotten = 2 * time.Hour

// One piece of work held now
type Waiter struct {
	// Its kind, and what it is, as the feature that asked says it
	Kind string `json:"kind"`
	What string `json:"what"`
	// Since when it waits, and why, in a sentence
	Since time.Time `json:"since"`
	Why   string    `json:"why"`
	// When it was last asked about
	Asked time.Time `json:"asked"`
	// The process of icebath it waits in
	Process int `json:"process"`
}

// What this process holds, by kind and what, and the folder it tells the other processes of the install in, known from the first
// settings asked with
var held struct {
	mu     sync.Mutex
	by     map[string]*Waiter
	folder string
}

// Where each process of icebath keeps the work it holds, a file of its pid, so Status and the doctor of any of them see it all
func folder(cfg *config.Config) string {
	return filepath.Join(cfg.Dir(), "cache", "power")
}

// Why the settings hold work of the kind now, a sentence; empty when they let it run. Work waits while the computer runs on its battery
// and the settings name its kind, unless its charge is above the one Runs anyway above gives; and while the system saves power, plugged in
// or not, as Wait in power saving says. A computer with no battery, or whose battery the system does not tell, never holds work
func Holds(cfg *config.Config, kind string) string {
	if !slices.Contains(cfg.GetStringSlice(powerconfig.Waits), kind) {
		return ""
	}
	b, has := proc.ReadBattery()
	if !has {
		return ""
	}
	if b.Saver && cfg.GetBool(powerconfig.Saver) {
		return "The computer saves power, so this waits until it no longer does."
	}
	if !b.Draining {
		return ""
	}
	above := cast.ToFloat64(cfg.Get(powerconfig.Above))
	if above > 0 && b.Percent >= 0 && float64(b.Percent) > above*100 {
		return ""
	}
	if b.Percent >= 0 {
		return "The computer runs on its battery, at " + strconv.Itoa(b.Percent) + "%, so this waits until it is plugged in."
	}
	return "The computer runs on its battery, so this waits until it is plugged in."
}

// Whether the settings hold the work now, as Holds says; work held is among what waits until a later ask lets it go
func Held(cfg *config.Config, kind, what string) bool {
	return Waits(cfg, kind, what) != ""
}

// Why the settings hold the work now, as Holds says, empty when it may run; work held is among what waits until a later ask lets it go
func Waits(cfg *config.Config, kind, what string) string {
	why := Holds(cfg, kind)
	note(cfg, kind, what, why)
	return why
}

// Returns once the settings let the work run, asking again every half a minute and counting it among what waits meanwhile: nil once it
// may run, the context's error when the context ends first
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

// Takes work out of what waits, as it went on without what the wall was waited for, such as files already on this computer
func Release(kind, what string) {
	note(nil, kind, what, "")
}

// Records work held, or lets it go when nothing holds it; what this process holds is written for the others whenever it changes, and
// every while it is asked about again
func note(cfg *config.Config, kind, what, why string) {
	held.mu.Lock()
	defer held.mu.Unlock()
	if cfg != nil && held.folder == "" {
		held.folder = folder(cfg)
	}
	key := kind + "\x00" + what
	changed := false
	if w, ok := held.by[key]; why == "" {
		changed = ok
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
		changed = !ok || w.Why != why || now.Sub(w.Asked) > forgotten/4
		w.Why, w.Asked = why, now
	}
	if changed {
		tell()
	}
}

// Writes what this process holds to its file, removing the file once it holds nothing; a write that fails leaves the others without it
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

// The work held now in every process of icebath that shares the settings folder, the longest waiting first: each asked about lately and
// still held by the settings as they read now. The file of a process that ended is removed
func Waiting(cfg *config.Config) []Waiter {
	held.mu.Lock()
	var out []Waiter
	for key, w := range held.by {
		if time.Since(w.Asked) > forgotten {
			delete(held.by, key)
			continue
		}
		out = append(out, *w)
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
		for _, w := range theirs {
			if time.Since(w.Asked) <= forgotten {
				out = append(out, w)
			}
		}
	}
	out = slices.DeleteFunc(out, func(w Waiter) bool { return Holds(cfg, w.Kind) == "" })
	slices.SortFunc(out, func(a, b Waiter) int { return cmp.Or(a.Since.Compare(b.Since), cmp.Compare(a.What, b.What)) })
	return out
}

// What a person calls the kind, as the settings list it
func Title(kind string) string {
	for _, k := range powerconfig.Kinds {
		if k.Value == kind {
			return k.Title
		}
	}
	return kind
}
