package migrate

import (
	"context"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/config"
	migrateconfig "github.com/lotekrelay/icebath/v2/internal/migrate/config"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Found pairs a registered Source with its discovered or previously imported locations.
type Found struct {
	Source Source
	Places []Spot
}

// Spot pairs a source Place with its latest active import, if any.
type Spot struct {
	Place Place
	// Latest non-undone import, or zero if never imported.
	Last Import
}

// Found returns sources detected in cfg's environment or present in the profile's import history.
func (m *Migrate) Found(cfg *config.Config) []Found {
	return m.found(context.Background(), cfg, true)
}

// Recorded returns the sources present in the profile's import history, at the places the history names, without searching the
// computer that runs icebath: what a caller elsewhere is shown, so it still sees and can undo what was imported into the profile.
func (m *Migrate) Recorded(cfg *config.Config) []Found {
	return m.found(context.Background(), cfg, false)
}

// found returns what Found does, or what Recorded does when search is false, looking at no further source once ctx ends.
func (m *Migrate) found(ctx context.Context, cfg *config.Config, search bool) []Found {
	record, err := Read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read import record")
	}
	var out []Found
	for _, source := range m.Sources() {
		if ctx.Err() != nil {
			return out
		}
		found := Found{Source: source}
		if search {
			for _, at := range source.Find(cfg) {
				last, _ := record.Last(source.Name, at.Path)
				found.Places = append(found.Places, Spot{Place: at, Last: last})
			}
		}
		for _, earlier := range record.Places() {
			if earlier.Source != source.Name {
				continue
			}
			// The place stands while any import from it is not undone, even when its newest one is: undoing that one leaves the import
			// before it in the profile, to be undone in turn.
			last, ok := record.Last(earlier.Source, earlier.Place)
			if !ok {
				continue
			}
			there := false
			for _, spot := range found.Places {
				there = there || samePlace(spot.Place.Path, earlier.Place)
			}
			if !there {
				found.Places = append(found.Places, Spot{Place: Place{Path: earlier.Place, Label: "previous import source"}, Last: last})
			}
		}
		if len(found.Places) > 0 {
			out = append(out, found)
		}
	}
	return out
}

// Start looks in the background, once, for other agents' setups and tells the user about them once if the offer is enabled. The look
// ends with ctx or Close, whichever comes first. Repeated calls do nothing, and so does a call after Close.
func (m *Migrate) Start(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.offered || m.closed {
		return
	}
	m.offered = true
	ctx, stop := context.WithCancel(ctx)
	m.stop = stop
	m.offering.Go(func() {
		defer stop()
		m.offer(ctx, m.config)
	})
}

// Close ends the look for other agents' setups and waits for it.
func (m *Migrate) Close() error {
	m.mu.Lock()
	m.closed = true
	stop := m.stop
	m.mu.Unlock()
	if stop != nil {
		stop()
	}
	m.offering.Wait()
	return nil
}

// Sends a one-time notification listing detected agent setups if enabled and not yet offered. When ctx ends before the record is written,
// the offer stays unwritten and untold, and a later start makes it.
func (m *Migrate) offer(ctx context.Context, cfg *config.Config) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Any("panic", r).Msg("Agent setup discovery failed")
		}
	}()
	m.mu.Lock()
	tell := m.tell
	m.mu.Unlock()
	if tell == nil || !cfg.GetBool(migrateconfig.Offer) {
		return
	}
	record, err := Read(cfg)
	if err != nil || !record.Offered.IsZero() || len(record.Imports) > 0 {
		return
	}
	var named []string
	for _, found := range m.found(ctx, cfg, true) {
		if len(found.Places) > 0 {
			named = append(named, found.Source.Title+" ("+Where(found.Places[0].Place)+")")
		}
	}
	if len(named) == 0 || ctx.Err() != nil {
		return
	}
	release, err := m.hold(cfg)
	if err != nil {
		return
	}
	defer release()
	if record, err = Read(cfg); err != nil || !record.Offered.IsZero() || ctx.Err() != nil {
		return
	}
	// Past the last look at ctx the offer is written and then told, which only adds a notice, so a stop never leaves it written but untold.
	record.Offered = time.Now().UTC()
	if err := m.keep(cfg, record); err != nil {
		log.Warn().Err(err).Msg("Failed to write import record")
		return
	}
	tell(cfg.Profile(), "icebath found configurations for "+strs.And(named)+". Run /migrate to preview and import settings, memory, "+
		"skills, and MCP servers into this profile.")
}
