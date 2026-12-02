// The bots of Grok Bot, read from the export each bot writes of itself, since the app keeps them in its account and has no export of its own
package migrate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// How the record and /migrate call Grok Bot
const Name = "grok-bot"

// What the program is called
const title = "Grok Bot"

// Folder of the skills it brings
const category = "grok-bot"

// Folders the app keeps its data in under the home folder: macOS, Linux, Windows
var appFolders = []string{"Library/Application Support/Grok Bot", ".config/Grok Bot", "AppData/Roaming/Grok Bot", "AppData/Local/Programs/Grok Bot",
	"Applications/Grok Bot.app"}

// Where the app is installed for every user on macOS
const systemApp = "/Applications/Grok Bot.app"

// Names an export file has in Downloads
var exportNames = []string{"grok-bot-export*.json", "grok-bot-export*.md", "grok-bot-export*.txt"}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "each bot's role, memories, facts about you, skills, routines and connected apps, from the export it writes",
		Find:    find,
		Read:    read,
		Options: migrate.BotOptions(title),
		Prompt:  prompt,
		Pasted:  true,
	}})
}

// The folder of downloads in the home folder of the profile's environment
func downloads(cfg *config.Config) string {
	return filepath.Join(migrate.Home(cfg), "Downloads")
}

// Export files in a folder: those named as an export in Downloads, any JSON, markdown or text file elsewhere, each mentioning the format,
// the oldest first so a newer export of a bot wins its merge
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

// Whether a file names the format of an export, which a look through a folder reads files for
func mentions(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.Size() > 8<<20 {
		return false
	}
	text, err := migrate.ReadText(path)
	return err == nil && strings.Contains(text, format)
}

// The app's folder of this computer, empty when it is not installed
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

// Exports in Downloads, then the app when it is installed, whose bots write an export once asked
func find(cfg *config.Config) []migrate.Place {
	var out []migrate.Place
	if len(exports(downloads(cfg), true)) > 0 {
		out = append(out, migrate.Place{Path: downloads(cfg), Label: "exports of Grok Bot in Downloads"})
	}
	if folder := app(cfg); folder != "" {
		out = append(out, migrate.Place{Path: folder, Label: "the Grok Bot app, whose bots each write an export once asked"})
	}
	return out
}

// The bots of the reply pasted, of an export file, of the exports in a folder, or, for the app, of the exports in Downloads
func read(_ context.Context, cfg *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	type source struct {
		label, text string
	}
	var sources []source
	switch {
	case strings.TrimSpace(ask.Text) != "":
		sources = append(sources, source{label: "the reply pasted", text: ask.Text})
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
		return migrate.Setup{}, errors.New("No export of Grok Bot was found. Copy the message of /migrate prompt grok-bot, send it in the chat " +
			"of each bot, then paste its reply on the Migrate page or save the file it attaches in Downloads.")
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
		return migrate.Setup{}, errors.New("No export could be read. " + strings.Join(problems, " "))
	}
	bots = merge(bots)
	setup := migrate.BotThings(title, category, bots, ask)
	for _, problem := range problems {
		setup.Notes = append(setup.Notes, "Not read: "+problem)
	}
	if redacted > 0 {
		setup.Notes = append(setup.Notes, fmt.Sprintf("%s that read as a key or a token were masked in the export and do not come.",
			strs.Count(redacted, "value")))
	}
	setup.Notes = append(setup.Notes, missed(cfg, bots, ask)...)
	return setup, nil
}

// What the app on this computer shows that no export carries: bots none was read of, and routines a bot made that its export left out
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
		notes = append(notes, "Bots of the Grok Bot app no export carries, which come once they export themselves too: "+strs.And(absent)+".")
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
			notes = append(notes, bot+" made routines its export left out: "+strs.And(left)+". Ask it to export again, naming them.")
		}
	}
	return notes
}
