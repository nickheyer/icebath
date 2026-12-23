// Package migrate imports OpenBot agents, memories, skills, routines, and enabled MCP servers from openbot.db.
package migrate

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Name identifies OpenBot in migration records and CLI commands.
const Name = "openbot"

const title = "OpenBot"

// Candidate OpenBot application data paths under the home directory.
var dataFolders = []string{"Library/Application Support/OpenBot", ".config/OpenBot", "AppData/Roaming/OpenBot"}

// Option ID for shared OpenBot MCP servers.
const servers = "servers"

func Register(registry *migrate.Registry) {
	options := append(migrate.BotOptions(title), migrate.Option{ID: servers, Title: "MCP servers",
		About: "Enabled OpenBot MCP servers with secrets and keys"})
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "agent roles, memories, skills, routines, and MCP servers",
		Find:    find,
		Read:    read,
		Options: options,
	}})
}

// find locates the directory containing openbot.db.
func find(cfg *config.Config) []migrate.Place {
	home := migrate.Home(cfg)
	for _, folder := range dataFolders {
		path := filepath.Join(home, folder)
		if fsx.IsFile(filepath.Join(path, database)) {
			return []migrate.Place{{Path: path, Label: "OpenBot database directory"}}
		}
	}
	return nil
}

// read imports agents and MCP servers from the OpenBot database at place.Path.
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
		setup.Notes = append(setup.Notes, "No agents found in OpenBot database.")
	}
	for _, server := range found.servers {
		thing := migrate.Thing{Key: "server/" + migrate.Slug(server.Name, "server"), Title: "MCP server " + server.Name,
			From: fsx.Tilde(filepath.Join(folder, database)) + ", projection_mcp_servers", Option: servers, Value: server}
		if len(server.Passed) > 0 {
			thing.Note = "Passed " + strings.Join(server.Passed, ", ") + " from the OpenBot environment; set them in the profile .env."
		}
		setup.Things = append(setup.Things, thing)
	}
	return setup, nil
}
