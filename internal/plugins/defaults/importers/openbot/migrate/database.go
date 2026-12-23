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

	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
	"github.com/lotekrelay/icebath/v2/pkg/sqlitex"
)

// OpenBot SQLite database filename.
const database = "openbot.db"

// Workspace skill subdirectories searched per OpenBot agent.
var skillFolders = []string{".agents/skills", ".claude/skills", ".opencode/skills", ".gemini/skills", ".cursor/skills", ".cline/skills",
	".clinerules/skills"}

// Marker file identifying built-in skills shipped with OpenBot.
const managed = ".openbot-managed.json"

// Maximum duration to wait for SQLite backup copy while OpenBot writes to the database.
const copyWait = 10 * time.Second

// held stores bots, shared MCP servers, and warnings extracted from the OpenBot database.
type held struct {
	bots     []migrate.Bot
	servers  []migrate.Server
	problems []string
}

// row represents one scanned SQL result row keyed by column name.
type row map[string]any

// rows executes query and returns all rows, returning nil if the table or column does not exist.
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

// text returns a trimmed string representation of column.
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

// json decodes the JSON value stored in column, returning nil if empty or invalid.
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

// pairs converts a JSON array of {key, value} objects into a string map.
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

// readDatabase copies openbot.db to a temporary file and reads agents, routines, memories, skills, and enabled MCP servers in read-only mode.
func readDatabase(ctx context.Context, folder, home string) (held, error) {
	scratch, err := os.MkdirTemp("", "icebath-openbot-")
	if err != nil {
		return held{}, err
	}
	defer os.RemoveAll(scratch)
	copied := filepath.Join(scratch, database)
	if err := sqlitex.Copy(ctx, filepath.Join(folder, database), copied, copyWait); err != nil {
		return held{}, fmt.Errorf("failed to read OpenBot database: %w", err)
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
			return held{}, errors.New("Missing projection_agents table; not a supported OpenBot database.")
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
			out.problems = append(out.problems, "Could not parse settings for agent "+migrate.Text(id)+"; skipping.")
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
			out.problems = append(out.problems, "MCP server "+name+" has neither a command nor a URL; skipping.")
			continue
		}
		switch passed := r.json("env_passthrough_json").(type) {
		case []any:
			server.Passed = migrate.Texts(passed)
		case map[string]any:
			// Sort keys so migration digests stay deterministic across runs.
			server.Passed = slices.Sorted(maps.Keys(passed))
		}
		out.servers = append(out.servers, server)
	}
	return out, nil
}

// split partitions values into plain and secret maps based on key naming.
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

// routine converts an OpenBot routine row into a migrate.Routine, normalizing interval schedules to UTC.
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
	out.Trigger, out.Details = "other", "No schedule (triggered manually, by script, or by webhook in OpenBot)"
	return out
}

// skills discovers custom skill folders in workspace, skipping OpenBot-managed skills.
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
