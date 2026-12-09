package migrate

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/sqlitex"
)

// File of OpenBot's database in its folder
const database = "openbot.db"

// Folders of an agent's workspace OpenBot lists skills in
var skillFolders = []string{".agents/skills", ".claude/skills", ".opencode/skills", ".gemini/skills", ".cursor/skills", ".cline/skills",
	".clinerules/skills"}

// Marker of a skill OpenBot ships itself, which stays with it
const managed = ".openbot-managed.json"

// Longest the copy of the database waits for OpenBot writing it
const copyWait = 10 * time.Second

// What OpenBot's database holds: its agents as bots, the MCP servers every agent shares, and the rows that did not read
type held struct {
	bots     []migrate.Bot
	servers  []migrate.Server
	problems []string
}

// What a query gives of one row, by column
type row map[string]any

// Runs a query for its rows. None for a table or a column this OpenBot does not have
func rows(ctx context.Context, db *sql.DB, query string, args ...any) ([]row, error) {
	found, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		if strings.Contains(err.Error(), "no such table") || strings.Contains(err.Error(), "no such column") {
			return nil, nil
		}
		return nil, err
	}
	defer found.Close()
	columns, err := found.Columns()
	if err != nil {
		return nil, err
	}
	var out []row
	for found.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for i := range values {
			pointers[i] = &values[i]
		}
		if err := found.Scan(pointers...); err != nil {
			return nil, err
		}
		r := row{}
		for i, column := range columns {
			if b, ok := values[i].([]byte); ok {
				r[column] = string(b)
			} else {
				r[column] = values[i]
			}
		}
		out = append(out, r)
	}
	return out, found.Err()
}

// Reads a column as text
func (r row) text(column string) string {
	switch v := r[column].(type) {
	case string:
		return strings.TrimSpace(v)
	case int64:
		return fmt.Sprint(v)
	case float64:
		return fmt.Sprint(v)
	}
	return ""
}

// Decodes the JSON a column holds, nil for none or for text that is no JSON
func (r row) json(column string) any {
	text := r.text(column)
	if text == "" {
		return nil
	}
	var value any
	if json.Unmarshal([]byte(text), &value) != nil {
		return nil
	}
	return value
}

// Joins the pairs of names and values OpenBot keeps for the variables and headers of a server into one table
func pairs(value any) map[string]string {
	list, _ := value.([]any)
	out := map[string]string{}
	for _, item := range list {
		pair, _ := item.(map[string]any)
		if key := migrate.Text(pair["key"]); key != "" {
			out[key] = migrate.Text(pair["value"])
		}
	}
	return out
}

// Reads OpenBot's database from a private copy of it, so OpenBot writing it goes on and nothing of it changes: every agent with its
// routines, memories and the skills of its workspace, and the MCP servers it turned on. Refused for a database of no OpenBot this knows
func readDatabase(ctx context.Context, folder, home string) (held, error) {
	scratch, err := os.MkdirTemp("", "icebath-openbot-")
	if err != nil {
		return held{}, err
	}
	defer os.RemoveAll(scratch)
	copied := filepath.Join(scratch, database)
	if err := sqlitex.Copy(ctx, filepath.Join(folder, database), copied, copyWait); err != nil {
		return held{}, fmt.Errorf("OpenBot's database could not be read: %w", err)
	}
	uri, err := sqlitex.URI(copied, "mode=ro")
	if err != nil {
		return held{}, err
	}
	db, err := sql.Open("sqlite", uri)
	if err != nil {
		return held{}, err
	}
	defer db.Close()
	var one int
	if err := db.QueryRowContext(ctx, "SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'projection_agents'").Scan(&one); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return held{}, errors.New("It holds no agents table, so it is no database of OpenBot, or one of a version icebath does not read yet.")
		}
		return held{}, err
	}
	var out held
	agents, err := rows(ctx, db, "SELECT * FROM projection_agents ORDER BY sort_order")
	if err != nil {
		return held{}, err
	}
	for _, agent := range agents {
		id := agent.text("agent_id")
		settings, _ := agent.json("agent_json").(map[string]any)
		if settings == nil {
			out.problems = append(out.problems, "The settings of the agent "+migrate.Text(id)+" do not read, so it stays out.")
			continue
		}
		workspace := migrate.Text(settings["workspacePath"])
		if workspace == "" {
			workspace = filepath.Join(home, "OpenBot", "Agents", id)
		}
		bot := migrate.Bot{Name: migrate.Text(settings["name"]), Title: migrate.Text(settings["title"]),
			Instructions: migrate.Text(settings["description"]), From: fsx.Tilde(filepath.Join(folder, database))}
		if bot.Name == "" {
			bot.Name = id
		}
		routines, err := rows(ctx, db, "SELECT r.*, t.schedule_json FROM projection_agent_routines r LEFT JOIN projection_routine_triggers t "+
			"ON t.routine_id = r.routine_id WHERE r.agent_id = ? ORDER BY r.created_at", id)
		if err != nil {
			return held{}, err
		}
		for _, r := range routines {
			bot.Routines = append(bot.Routines, routine(r))
		}
		memories, err := rows(ctx, db, "SELECT text FROM projection_agent_memories WHERE agent_id = ? ORDER BY created_at", id)
		if err != nil {
			return held{}, err
		}
		for _, m := range memories {
			if text := m.text("text"); text != "" {
				bot.Memories = append(bot.Memories, text)
			}
		}
		bot.Skills = skills(workspace)
		out.bots = append(out.bots, bot)
	}
	servers, err := rows(ctx, db, "SELECT * FROM projection_mcp_servers WHERE enabled = 1 ORDER BY position")
	if err != nil {
		return held{}, err
	}
	for _, r := range servers {
		name := r.text("name")
		if name == "" {
			continue
		}
		server := migrate.Server{Name: name}
		if r.text("transport") == "http" {
			server.URL = r.text("url")
			server.Headers, server.SecretHeaders = split(pairs(r.json("headers_json")))
		} else {
			server.Command, server.Cwd = r.text("command"), r.text("working_directory")
			server.Args = migrate.Texts(r.json("args_json"))
			server.Env, server.Secrets = split(pairs(r.json("env_json")))
		}
		if server.URL == "" && server.Command == "" {
			out.problems = append(out.problems, "The MCP server "+name+" has no command and no address, so it stays out.")
			continue
		}
		switch passed := r.json("env_passthrough_json").(type) {
		case []any:
			server.Passed = migrate.Texts(passed)
		case map[string]any:
			// In the order of their names, so each reading of the server sums up the same
			server.Passed = slices.Sorted(maps.Keys(passed))
		}
		out.servers = append(out.servers, server)
	}
	return out, nil
}

// Values of a table split into those that hold no secret and those whose names say they hold one
func split(values map[string]string) (plain, secret map[string]string) {
	plain, secret = map[string]string{}, map[string]string{}
	for name, value := range values {
		if migrate.SecretKey(name) {
			secret[name] = value
		} else {
			plain[name] = value
		}
	}
	return plain, secret
}

// Reads a routine of OpenBot as the routines of every program of bots are read: on its schedule when one fits a scheduled job, an interval
// in UTC as its anchor is, on an event otherwise with what its schedule said
func routine(r row) migrate.Routine {
	out := migrate.Routine{Name: r.text("name"), Instruction: r.text("instruction"), Zone: r.text("timezone")}
	if out.Name == "" {
		out.Name = "routine"
	}
	if out.Zone == "" {
		out.Zone = "UTC"
	}
	if active, ok := r["active"]; ok {
		n, _ := whole(active)
		out.Paused = n == 0
	}
	schedule, _ := r.json("schedule_json").(map[string]any)
	if schedule != nil {
		if expression, ok := cron(schedule, out.Zone); ok {
			out.Schedule, out.Trigger = expression, "schedule"
			if migrate.Text(schedule["kind"]) == "interval" {
				out.Zone = "UTC"
			}
			return out
		}
		text, _ := json.Marshal(schedule)
		out.Trigger, out.Details = "other", "OpenBot schedule "+string(text)
		return out
	}
	out.Trigger, out.Details = "other", "No schedule: run by hand, a script or a webhook in OpenBot"
	return out
}

// The agent's own skill folders of its workspace, one a name, those OpenBot ships left with it
func skills(workspace string) []migrate.BotSkill {
	var out []migrate.BotSkill
	seen := map[string]bool{}
	for _, rel := range skillFolders {
		root := filepath.Join(workspace, filepath.FromSlash(rel))
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			folder := filepath.Join(root, entry.Name())
			if seen[entry.Name()] || !fsx.IsFile(filepath.Join(folder, "SKILL.md")) || fsx.Exists(filepath.Join(folder, managed)) {
				continue
			}
			seen[entry.Name()] = true
			out = append(out, migrate.BotSkill{Name: entry.Name(), Folder: folder})
		}
	}
	return out
}
