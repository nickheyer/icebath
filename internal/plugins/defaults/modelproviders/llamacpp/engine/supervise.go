package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	llamacppconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

const (
	// Intervals for server health monitoring, idle model sweeping, and preset refitting.
	watchEvery = 2 * time.Second
	SweepEvery = 2 * time.Minute
	refitEvery = 30 * time.Second
	// standbyEvery delays retries when opening supervise.lock fails.
	standbyEvery = 15 * time.Second
	// settled resets restart backoff after the server stays healthy for this duration.
	settled = 10 * time.Minute
)

// Backoff delays before restarting a crashed server.
var restarts = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, time.Minute}

// Supervise manages the shared server lifecycle across icebath processes, restarting crashed instances, unloading idle models,
// refitting presets, and stopping when idle or on battery.
func (e *Engine) Supervise(ctx context.Context, cfg *config.Config) error {
	lock := filepath.Join(e.Dir(), "supervise.lock")
	var release func()
	for release == nil {
		held, ok, err := fsx.TryLock(lock)
		if ok {
			release = held
			continue
		}
		if err == nil {
			// Another icebath process owns supervision. Wait for the lock.
			e.setUnready("")
			held, err = fsx.AwaitLock(ctx, lock)
			if err == nil {
				release = held
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
		}
		e.setUnready("Cannot supervise local models: " + err.Error())
		pause := time.NewTimer(standbyEvery)
		select {
		case <-ctx.Done():
			pause.Stop()
			return nil
		case <-pause.C:
		}
	}
	defer release()
	defer e.leave(cfg)
	// Watch server.json by filename since processes replace or remove it atomically.
	watch := fsx.NewNameWatch(e.recordPath())
	defer watch.Close()
	var deaths int
	var lastDeath, empty, swept, refitted, refreshed time.Time
	// Start true so the first tick runs after watchEvery even if a server is already running.
	recorded := true
	for {
		// Poll periodically while a server is recorded. Otherwise rely on the file watcher if trusted.
		var timer *time.Timer
		var due <-chan time.Time
		if recorded || !watch.Trusted() {
			timer = time.NewTimer(watchEvery)
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
			// Whatever wrote or removed server.json changed the server's state, which the overview and the catalog both read.
			e.shift()
			e.restock()
		case <-e.spawned:
		case <-due:
		}
		if timer != nil {
			timer.Stop()
		}
		if ctx.Err() != nil {
			return nil
		}
		var r Record
		if r, recorded = e.record(); !recorded {
			empty = time.Time{}
			continue
		}
		// Refresh the Hugging Face catalog periodically while local models are active.
		if time.Since(refreshed) > time.Hour {
			refreshed = time.Now()
			go e.offers(ctx, cfg, true)
		}
		if !r.Live() {
			if !lastDeath.IsZero() && time.Since(lastDeath) > settled {
				deaths = 0
			}
			wait := restarts[min(deaths, len(restarts)-1)]
			deaths++
			lastDeath = time.Now()
			e.noteDeath()
			log.Warn().Int("pid", r.PID).Dur("wait", wait).Msg("Local model server exited unexpectedly, scheduling restart")
			e.setUnready(fmt.Sprintf("Local model server exited unexpectedly. Restarting in %s.", wait))
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			if _, err := e.Start(ctx, cfg, nil); err != nil {
				e.setUnready("Failed to restart local model server: " + err.Error())
				log.Warn().Err(err).Msg("Failed to restart local model server")
				e.forget()
			} else {
				e.setUnready("")
			}
			continue
		}
		e.setUnready("")
		if e.battery() == llamacppconfig.BatteryPause {
			log.Info().Msg("Stopping local model server on battery power")
			e.Stop(cfg)
			continue
		}
		listed, err := e.Listed(ctx, r)
		if err != nil {
			continue
		}
		busy := slices.ContainsFunc(listed, func(l Listed) bool { return resident(l.Status) || l.Status == "loading" })
		switch {
		case busy:
			empty = time.Time{}
		case empty.IsZero():
			empty = time.Now()
		case e.config.GetDuration(llamacppconfig.IdleStop) > 0 && time.Since(empty) > e.config.GetDuration(llamacppconfig.IdleStop):
			log.Info().Msg("Stopping idle local model server")
			e.Stop(cfg)
			continue
		}
		if unload := e.IdleUnload(); unload > 0 && time.Since(swept) > min(SweepEvery, unload/2) {
			swept = time.Now()
			used := e.Used()
			for _, m := range listed {
				if !resident(m.Status) || since(used[m.ID]) < unload {
					continue
				}
				if idle, err := e.Idle(ctx, r, m.ID); err != nil || !idle {
					continue
				}
				if err := e.Unload(ctx, r, m.ID); err != nil {
					log.Warn().Err(err).Str("model", m.ID).Msg("Failed to unload idle local model")
					continue
				}
				log.Info().Str("model", m.ID).Msg("Unloaded idle local model")
			}
		}
		if !busy && time.Since(refitted) > refitEvery {
			refitted = time.Now()
			e.refit(ctx, r)
		}
	}
}

// leave stops the managed server if no other icebath server process remains active.
func (e *Engine) leave(cfg *config.Config) {
	if _, ok := e.Running(); !ok {
		return
	}
	for _, p := range install.OfSettings(install.Processes(), cfg.Dir()) {
		if p.PID != os.Getpid() && p.Purpose == install.Server && p.Live() {
			return
		}
	}
	log.Info().Msg("Stopping local model server as last icebath instance exits")
	e.Stop(cfg)
}

// Unready returns the current supervision error message, or empty when healthy.
func (e *Engine) Unready() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.unready
}

// setUnready keeps why supervision is unhealthy, empty when it is healthy, and wakes the watchers of the overview when that changed.
func (e *Engine) setUnready(text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.unready != text {
		e.unready = text
		wake(&e.shifted)
	}
}

// Deaths returns timestamps of the last 50 unexpected server exits.
func (e *Engine) Deaths() []time.Time {
	var out []time.Time
	if data, err := os.ReadFile(filepath.Join(e.Dir(), "deaths.json")); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// noteDeath appends the current timestamp to deaths.json, keeping the newest 50.
func (e *Engine) noteDeath() {
	deaths := append(e.Deaths(), time.Now())
	deaths = deaths[max(0, len(deaths)-50):]
	data, err := json.Marshal(deaths)
	if err == nil {
		err = fsx.Write(filepath.Join(e.Dir(), "deaths.json"), data, 0o644)
	}
	if err != nil {
		log.Warn().Err(err).Msg("Failed to record server exit timestamp")
		return
	}
	e.shift()
}
