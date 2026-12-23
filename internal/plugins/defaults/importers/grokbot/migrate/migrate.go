// Package migrate imports Grok Bot roles, memories, user facts, skills, routines, and apps from bot-generated JSON exports.
package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Name identifies Grok Bot in migration records and CLI commands.
const Name = "grok-bot"

const title = "Grok Bot"

// Category directory for imported Grok Bot skills.
const category = "grok-bot"

// Candidate Grok Bot application data paths under the home directory.
var appFolders = []string{"Library/Application Support/Grok Bot", ".config/Grok Bot", "AppData/Roaming/Grok Bot", "AppData/Local/Programs/Grok Bot",
	"Applications/Grok Bot.app"}

// System-wide macOS application path.
const systemApp = "/Applications/Grok Bot.app"

// Glob patterns for Grok Bot export files in Downloads.
var exportNames = []string{"grok-bot-export*.json", "grok-bot-export*.md", "grok-bot-export*.txt"}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "bot roles, memories, user facts, skills, routines, and connected apps from exported JSON",
		Find:    find,
		Read:    read,
		Options: migrate.BotOptions(title),
		Prompt:  prompt,
		Pasted:  true,
	}})
}

// downloads returns the user Downloads directory.
func downloads(cfg *config.Config) string {
	return filepath.Join(migrate.Home(cfg), "Downloads")
}

// exports finds Grok Bot export files in folder sorted oldest-first so newer files override older ones during merge.
func exports(folder string, named bool) []string {
	patterns := exportNames
	if !named {
		patterns = []string{"*.json", "*.md", "*.txt"}
	}
	var found []string
	for _, pattern := range patterns {
		matches, _ := filepath.Glob(filepath.Join(folder, pattern))
		for _, path := range matches {
			if fsx.IsFile(path) && !slices.Contains(found, path) && mentions(path) {
				found = append(found, path)
			}
		}
	}
	slices.SortStableFunc(found, func(a, b string) int {
		ai, _ := os.Stat(a)
		bi, _ := os.Stat(b)
		if ai != nil && bi != nil && !ai.ModTime().Equal(bi.ModTime()) {
			return ai.ModTime().Compare(bi.ModTime())
		}
		return strings.Compare(filepath.Base(a), filepath.Base(b))
	})
	return found
}

// mentions reports whether path is small enough to scan and contains the Grok Bot export format identifier.
func mentions(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() > 8<<20 {
		return false
	}
	text, err := migrate.ReadText(path)
	return err == nil && strings.Contains(text, format)
}

// app returns the installed Grok Bot data or application directory, or "" if not found.
func app(cfg *config.Config) string {
	home := migrate.Home(cfg)
	for _, folder := range appFolders {
		if path := filepath.Join(home, folder); fsx.Exists(path) {
			return path
		}
	}
	if fsx.Exists(systemApp) {
		return systemApp
	}
	return ""
}

// find locates Grok Bot exports in Downloads and any local Grok Bot installation.
func find(cfg *config.Config) []migrate.Place {
	var out []migrate.Place
	if len(exports(downloads(cfg), true)) > 0 {
		out = append(out, migrate.Place{Path: downloads(cfg), Label: "Grok Bot exports in Downloads"})
	}
	if folder := app(cfg); folder != "" {
		out = append(out, migrate.Place{Path: folder, Label: "Grok Bot app (bots generate exports when prompted)"})
	}
	return out
}

// read parses Grok Bot exports from pasted text, a single file, or export files in a directory.
func read(_ context.Context, cfg *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	type source struct {
		label, text string
	}
	var sources []source
	switch {
	case strings.TrimSpace(ask.Text) != "":
		sources = append(sources, source{label: "pasted reply", text: ask.Text})
	case fsx.IsFile(place.Path):
		text, err := migrate.ReadText(place.Path)
		if err != nil {
			return migrate.Setup{}, err
		}
		sources = append(sources, source{label: fsx.Tilde(place.Path), text: text})
	default:
		folder := place.Path
		named := true
		switch {
		case folder == app(cfg):
			folder = downloads(cfg)
		case folder != downloads(cfg):
			named = false
		}
		for _, path := range exports(folder, named) {
			text, err := migrate.ReadText(path)
			if err != nil {
				continue
			}
			sources = append(sources, source{label: fsx.Tilde(path), text: text})
		}
	}
	if len(sources) == 0 {
		return migrate.Setup{}, errors.New("No Grok Bot export was found. Copy the prompt from /migrate prompt grok-bot, send it to each " +
			"bot, then paste the reply with /migrate paste grok-bot or save the attached file in Downloads.")
	}
	var bots []migrate.Bot
	var problems []string
	redacted := 0
	for _, s := range sources {
		parsed, err := parse(s.text)
		if err != nil {
			problems = append(problems, s.label+": "+err.Error())
			continue
		}
		for _, bot := range parsed {
			n := redact(&bot)
			redacted += n
			bot.From = s.label
			bots = append(bots, bot)
		}
	}
	if len(bots) == 0 {
		return migrate.Setup{}, errors.New("Could not read any Grok Bot export. " + strings.Join(problems, " "))
	}
	bots = merge(bots)
	setup := migrate.BotThings(title, category, bots, ask)
	for _, problem := range problems {
		setup.Notes = append(setup.Notes, "Skipped: "+problem)
	}
	if redacted > 0 {
		setup.Notes = append(setup.Notes, fmt.Sprintf("%s matching secret/token patterns were redacted from the export.",
			strs.Count(redacted, "value")))
	}
	// The Grok Bot app's cache is read on the computer that runs icebath, which a caller elsewhere has nothing read on (Ask.Elsewhere).
	if !ask.Elsewhere {
		setup.Notes = append(setup.Notes, missed(cfg, bots, ask)...)
	}
	return setup, nil
}

// missed compares imported bots and routines against the local Grok Bot client cache and warns about missing items.
func missed(cfg *config.Config, bots []migrate.Bot, ask migrate.Ask) []string {
	cache := readCache(migrate.Home(cfg))
	exported := map[string]map[string]bool{}
	for _, bot := range bots {
		routines := map[string]bool{}
		for _, r := range bot.Routines {
			routines[migrate.Slug(r.Name, "routine")] = true
		}
		exported[strings.ToLower(strings.TrimSpace(bot.Name))] = routines
	}
	var notes, absent []string
	for _, bot := range cache.bots {
		if _, ok := exported[strings.ToLower(bot)]; !ok {
			absent = append(absent, bot)
		}
	}
	if len(absent) > 0 && len(ask.Parts) == 0 {
		notes = append(notes, "Grok Bot app bots not included in this export (they will be imported once exported too): "+strs.And(absent)+".")
	}
	for _, bot := range cache.routineBots {
		have, known := exported[strings.ToLower(bot)]
		if !known {
			continue
		}
		var left []string
		for _, name := range cache.routines[bot] {
			if !have[migrate.Slug(name, "routine")] {
				left = append(left, name)
			}
		}
		if len(left) > 0 {
			notes = append(notes, bot+" has routines missing from its export: "+strs.And(left)+". Re-run the export prompt asking specifically for them.")
		}
	}
	return notes
}
