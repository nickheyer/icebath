package migrate

import (
	"time"

	"github.com/rs/zerolog/log"

	"github.com/nickheyer/icebath/v2/internal/config"
	migrateconfig "github.com/nickheyer/icebath/v2/internal/migrate/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// A program whose setup is on this computer, with the places it keeps it and what the profile did with each
type Found struct {
	Source Source
	Places []Spot
}

// A place a program keeps its setup, and the newest import of it into the profile, if any
type Spot struct {
	Place Place
	// Newest import of it not taken back, zero for none
	Last Import
}

// Programs whose setup is on this computer as the environment of the profile names it, in the order they were registered, each with the
// imports the profile made of it; a program none of whose places is there and that the profile never imported is left out
func (m *Migrate) Found(cfg *config.Config) []Found {
	record, err := Read(cfg)
	if err != nil {
		log.Warn().Err(err).Msg("The record of imports could not be read")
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
				found.Places = append(found.Places, Spot{Place: Place{Path: earlier.Place, Label: "where it was imported from"}, Last: earlier})
			}
		}
		if len(found.Places) > 0 {
			out = append(out, found)
		}
	}
	return out
}

// Offers the profile in use, once, to bring in the setups of other agent programs found on this computer, unless the settings turn
// the offer off; at its first start, in the background
func (m *Migrate) Start() {
	go m.offer(m.config)
}

// Tells the person on the profile of the settings which setups were found and how to bring them in, the first time any is found
func (m *Migrate) offer(cfg *config.Config) {
	defer func() {
		if r := recover(); r != nil {
			log.Error().Any("panic", r).Msg("Looking for the setups of other agents failed")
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
		log.Warn().Err(err).Msg("The record of imports could not be written")
		return
	}
	tell(cfg.Profile(), "icebath found the setup of "+strs.And(named)+" on this computer. /migrate shows what of it can come into this "+
		"profile, such as its settings, memory, skills and MCP servers, and brings it in once you say so.")
}
