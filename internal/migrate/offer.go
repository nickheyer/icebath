package migrate

import (
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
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
	record, err := Read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("Failed to read import record")
	}
	var out []Found
	for _, source := range m.Sources() {
		found := Found{Source: source}
		for _, at := range source.Find(cfg) {
			last, _ := record.Last(source.Name, at.Path)
			found.Places = append(found.Places, Spot{Place: at, Last: last})
		}
		for _, earlier := range record.Places() {
			if earlier.Source != source.Name || earlier.State == Undone {
				continue
			}
			there := false
			for _, spot := range found.Places {
				there = there || samePlace(spot.Place.Path, earlier.Place)
			}
			if !there {
				found.Places = append(found.Places, Spot{Place: Place{Path: earlier.Place, Label: "previous import source"}, Last: earlier})
			}
		}
		if len(found.Places) > 0 {
			out = append(out, found)
		}
	}
	return out
}

// Start checks asynchronously for other agent setups and notifies the user once if enabled.
func (m *Migrate) Start() {
	go m.offer(m.config)
}

// Sends a one-time notification listing detected agent setups if enabled and not yet offered.
func (m *Migrate) offer(cfg *config.Config) {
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
	for _, found := range m.Found(cfg) {
		if len(found.Places) > 0 {
			named = append(named, found.Source.Title+" ("+Where(found.Places[0].Place)+")")
		}
	}
	if len(named) == 0 {
		return
	}
	release, err := m.hold(cfg)
	if err != nil {
		return
	}
	defer release()
	if record, err = Read(cfg); err != nil || !record.Offered.IsZero() {
		return
	}
	record.Offered = time.Now().UTC()
	if err := write(cfg, record); err != nil {
		log.Warn().Err(err).Msg("Failed to write import record")
		return
	}
	tell(cfg.Profile(), "icebath found configurations for "+strs.And(named)+". Run /migrate to preview and import settings, memory, "+
		"skills, and MCP servers into this profile.")
}
