// The agents of OpenBot, read from a private copy of the database OpenBot keeps them in, with the skills of their workspaces and the MCP
// servers it turned on
package migrate

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How the record and /migrate call OpenBot
const Name = "openbot"

// What the program is called
const title = "OpenBot"

// Folders OpenBot keeps its data in under the home folder: macOS, Linux, Windows
var dataFolders = []string{"Library/Application Support/OpenBot", ".config/OpenBot", "AppData/Roaming/OpenBot"}

// Option of the MCP servers every agent of OpenBot shares
const servers = "servers"

func Register(registry *migrate.Registry) {
	options := append(migrate.BotOptions(title), migrate.Option{ID: servers, Title: "MCP servers",
		About: "The servers OpenBot turned on, their secrets with keys"})
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "each agent's role, memories, skills and routines, and its MCP servers",
		Find:    find,
		Read:    read,
		Options: options,
	}})
}

// The folder holding openbot.db
func find(cfg *config.Config) []migrate.Place {
	home := migrate.Home(cfg)
	for _, folder := range dataFolders {
		path := filepath.Join(home, folder)
		if fsx.IsFile(filepath.Join(path, database)) {
			return []migrate.Place{{Path: path, Label: "the folder of OpenBot's database"}}
		}
	}
	return nil
}

// The agents and servers of the database in the folder, or of the database file given
func read(ctx context.Context, cfg *config.Config, place migrate.Place, ask migrate.Ask) (migrate.Setup, error) {
	folder := place.Path
	if filepath.Base(folder) == database && fsx.IsFile(folder) {
		folder = filepath.Dir(folder)
	}
	found, err := readDatabase(ctx, folder, migrate.Home(cfg))
	if err != nil {
		return migrate.Setup{}, err
	}
	setup := migrate.BotThings(title, Name, found.bots, ask)
	setup.Notes = append(setup.Notes, found.problems...)
	if len(found.bots) == 0 {
		setup.Notes = append(setup.Notes, "OpenBot holds no agents.")
	}
	for _, server := range found.servers {
		thing := migrate.Thing{Key: "server/" + migrate.Slug(server.Name, "server"), Title: "MCP server " + server.Name,
			From: fsx.Tilde(filepath.Join(folder, database)) + ", projection_mcp_servers", Option: servers, Value: server}
		if len(server.Passed) > 0 {
			thing.Note = "OpenBot handed it " + strings.Join(server.Passed, ", ") + " from its own environment; it gets them from the profile's " +
				"environment here, so set them in its .env."
		}
		setup.Things = append(setup.Things, thing)
	}
	return setup, nil
}
