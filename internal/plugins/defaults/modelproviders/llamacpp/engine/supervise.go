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

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	llamacppconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/modelproviders/llamacpp/config"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

const (
	// How often the supervisor looks at the server, at the idle models, and at the windows the free memory allows
	watchEvery = 2 * time.Second
	sweepEvery = 2 * time.Minute
	refitEvery = 30 * time.Second
	// standbyEvery pauses a retry after the supervise lock failed to open.
	standbyEvery = 15 * time.Second
	// How long a server runs well before the waits of its restarts start over
	settled = 10 * time.Minute
)

// Waits before each start of a server that died, the last one repeated
var restarts = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, time.Minute}

// Keeps the server of the settings folder well while this icebath supervises it, which one icebath of the folder does at a time, the others
// waiting their turn: a server that died started again after a wait growing with each death, on the next backend of the ladder when its
// own does not start; models nothing asked for past their idle time unloaded; the server stopped once nothing was loaded past its time, or
// on battery when the models pause; the windows planned again as the free memory moves; the catalog read again from icebath.app every
// few hours. As it ends it leaves the server to the other icebaths of the folder, and stops it when none is left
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
			// Another icebath supervises, so this one waits in the system for its turn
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
		e.setUnready("The local models can't be supervised here: " + err.Error())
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
	// Every icebath writes the record by a rename and removes it whole, which a name watch hears on every system without opening the file
	watch := fsx.NewNameWatch(e.recordPath())
	defer watch.Close()
	var deaths int
	var lastDeath, empty, swept, refitted, refreshed time.Time
	// recorded starts true so the first look comes after watchEvery, as for a server that already runs
	recorded := true
	for {
		// A live server's death, its idle time, the battery and the free memory tell nothing, so a record keeps the period. Without one, a
		// trusted watch wakes the supervisor once a record is written
		var timer *time.Timer
		var due <-chan time.Time
		if recorded || !watch.Trusted() {
			timer = time.NewTimer(watchEvery)
			due = timer.C
		}
		select {
		case <-ctx.Done():
		case <-watch.Changed():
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
		// The catalog is read again only while local models are in use
		if time.Since(refreshed) > time.Hour {
			refreshed = time.Now()
			go func() {
				if _, err := e.Catalog().Refresh(ctx, cfg.Getenv, false); err != nil {
					log.Debug().Err(err).Msg("The catalog of local models was not read again")
				}
			}()
		}
		if !r.Live() {
			if !lastDeath.IsZero() && time.Since(lastDeath) > settled {
				deaths = 0
			}
			wait := restarts[min(deaths, len(restarts)-1)]
			deaths++
			lastDeath = time.Now()
			e.noteDeath()
			log.Warn().Int("pid", r.PID).Dur("wait", wait).Msg("The local model server ended, and starts again")
			e.setUnready(fmt.Sprintf("The local model server ended, and starts again in %s.", wait))
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(wait):
			}
			if _, err := e.Start(ctx, cfg, nil); err != nil {
				e.setUnready("The local model server could not start again: " + err.Error())
				log.Warn().Err(err).Msg("The local model server could not start again")
				e.forget()
			} else {
				e.setUnready("")
			}
			continue
		}
		e.setUnready("")
		if e.battery() == llamacppconfig.BatteryPause {
			log.Info().Msg("The local model server stops while the computer runs on battery")
			e.Stop(cfg)
			continue
		}
		listed, err := e.Listed(ctx, r)
		if err != nil {
			continue
		}
		busy := slices.ContainsFunc(listed, func(l Listed) bool { return resident[l.Status] || l.Status == "loading" })
		switch {
		case busy:
			empty = time.Time{}
		case empty.IsZero():
			empty = time.Now()
		case e.config.GetDuration(llamacppconfig.IdleStop) > 0 && time.Since(empty) > e.config.GetDuration(llamacppconfig.IdleStop):
			log.Info().Msg("The local model server stops, as no model was loaded for its idle time")
			e.Stop(cfg)
			continue
		}
		if unload := e.idleUnload(); unload > 0 && time.Since(swept) > min(sweepEvery, unload/2) {
			swept = time.Now()
			used := e.Used()
			for _, m := range listed {
				if !resident[m.Status] || since(used[m.ID]) < unload {
					continue
				}
				if idle, err := e.Idle(ctx, r, m.ID); err != nil || !idle {
					continue
				}
				if err := e.Unload(ctx, r, m.ID); err != nil {
					log.Warn().Err(err).Str("model", m.ID).Msg("An idle local model could not be unloaded")
					continue
				}
				log.Info().Str("model", m.ID).Msg("A local model nothing asked for was unloaded")
			}
		}
		if !busy && time.Since(refitted) > refitEvery {
			refitted = time.Now()
			e.refit(ctx, r)
		}
	}
}

// Leaves the server to the other icebath servers of the settings folder, one of which supervises it next, or stops it when none runs
func (e *Engine) leave(cfg *config.Config) {
	if _, ok := e.Running(); !ok {
		return
	}
	for _, p := range install.OfSettings(install.Processes(), cfg.Dir()) {
		if p.PID != os.Getpid() && p.Purpose == install.Server && p.Live() {
			return
		}
	}
	log.Info().Msg("The local model server stops with the last icebath that uses it")
	e.Stop(cfg)
}

// Why the supervision is not well now, empty when it is
func (e *Engine) Unready() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.unready
}

func (e *Engine) setUnready(text string) {
	e.mu.Lock()
	e.unready = text
	e.mu.Unlock()
}

// Times the server ended without being stopped, the newest 50, which every icebath of the folder reads
func (e *Engine) Deaths() []time.Time {
	var out []time.Time
	if data, err := os.ReadFile(filepath.Join(e.Dir(), "deaths.json")); err == nil {
		_ = json.Unmarshal(data, &out)
	}
	return out
}

// Keeps that the server ended without being stopped
func (e *Engine) noteDeath() {
	deaths := append(e.Deaths(), time.Now())
	deaths = deaths[max(0, len(deaths)-50):]
	data, err := json.Marshal(deaths)
	if err == nil {
		err = fsx.Write(filepath.Join(e.Dir(), "deaths.json"), data, 0o644)
	}
	if err != nil {
		log.Warn().Err(err).Msg("That the local model server ended could not be kept")
	}
}
