// The setup of OpenClaw, and of ClawdBot and MoltBot as it was called before: its persona, memory, skills, chat apps and the people let
// in on them, keys, model, MCP servers, approvals, scheduled jobs and sessions, each option of its catalog taken or left, and what has no
// place here kept for the person; and its folder put aside once the person asks
package migrate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/migrate"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
)

// How the record and /migrate call OpenClaw
const Name = "openclaw"

// What the program is called
const title = "OpenClaw"

// Where OpenClaw keeps its state under the home folder, a folder of each name it went by, its current name first
var folders = []string{".openclaw", ".clawdbot", ".moltbot"}

// Value the person may give: the folder its workspace instructions go to
const workspaceField = "workspace"

// The option catalog of OpenClaw's migration, in the order a plan lists them; those that move keys come only with keys
var options = []migrate.Option{
	{ID: "soul", Title: "SOUL.md", About: "Its persona, as who the agent is"},
	{ID: "workspace-agents", Title: "Workspace instructions", About: "Its AGENTS.md, into a folder you give"},
	{ID: "memory", Title: "MEMORY.md", About: "Its long-term memory, as the agent's notes"},
	{ID: "user-profile", Title: "USER.md", About: "What it knew of you"},
	{ID: "messaging-settings", Title: "Messaging settings", About: "People let in on Telegram, and its working folder"},
	{ID: "secret-settings", Title: "Allowlisted secrets", About: "The Telegram bot token", Keys: true},
	{ID: "command-allowlist", Title: "Command allowlist", About: "Commands it ran without asking"},
	{ID: "skills", Title: "User skills", About: "Skills of its workspace, scanned before they come"},
	{ID: "tts-assets", Title: "TTS assets", About: "Files of its voices, kept for you"},
	{ID: "discord-settings", Title: "Discord settings", About: "The bot token and the people let in"},
	{ID: "slack-settings", Title: "Slack settings", About: "The tokens and the people let in"},
	{ID: "whatsapp-settings", Title: "WhatsApp settings", About: "The people let in"},
	{ID: "signal-settings", Title: "Signal settings", About: "The account, its address and the people let in"},
	{ID: "provider-keys", Title: "Provider API keys", About: "Keys of model providers, into the profile's .env", Keys: true},
	{ID: "model-config", Title: "Default model", About: "The model it answered with"},
	{ID: "tts-config", Title: "TTS configuration", About: "Its voice provider and voices"},
	{ID: "shared-skills", Title: "Shared skills", About: "Skills shared by its agents and yours"},
	{ID: "daily-memory", Title: "Daily memory files", About: "Its daily notes, as the agent's notes"},
	{ID: "archive", Title: "Archive unmapped docs", About: "Files with no place here, kept for you"},
	{ID: "mcp-servers", Title: "MCP servers", About: "Its servers, their secrets with keys"},
	{ID: "plugins-config", Title: "Plugins configuration", About: "Its plugins and extensions, kept for you"},
	{ID: "cron-jobs", Title: "Cron and scheduled tasks", About: "Its jobs as scheduled jobs, paused"},
	{ID: "hooks-config", Title: "Hooks and webhooks", About: "Its hooks, kept for you"},
	{ID: "agent-config", Title: "Agent defaults", About: "Thinking, run time, compaction, time zone and sandbox"},
	{ID: "gateway-config", Title: "Gateway configuration", About: "Its gateway, kept for you"},
	{ID: "session-config", Title: "Session configuration", About: "Its session settings, kept for you"},
	{ID: "full-providers", Title: "Full model providers", About: "Providers of its own, with their addresses"},
	{ID: "deep-channels", Title: "Deep channel configuration", About: "Matrix, Mattermost, IRC and more"},
	{ID: "browser-config", Title: "Browser configuration", About: "The browser it attached to"},
	{ID: "tools-config", Title: "Tools configuration", About: "Command time limit and web search key"},
	{ID: "approvals-config", Title: "Approval rules", About: "How it asked before risky commands"},
	{ID: "memory-backend", Title: "Memory backend", About: "Its memory service, kept for you"},
	{ID: "skills-config", Title: "Skills registry", About: "Its settings of skills, kept for you"},
	{ID: "ui-identity", Title: "UI and identity", About: "Its look and name, kept for you"},
	{ID: "logging-config", Title: "Logging and diagnostics", About: "Its log settings, kept for you"},
	{ID: "sessions", Title: "Sessions", About: "Its conversations, as sessions here"},
}

// Options a preset takes: all of the catalog but those named
func every(leave ...string) []string {
	var out []string
	for _, option := range options {
		if !slices.Contains(leave, option.ID) {
			out = append(out, option.ID)
		}
	}
	return out
}

func Register(registry *migrate.Registry) {
	registry.Register(migrate.Sources{{
		Name:    Name,
		Title:   title,
		About:   "its persona, memory, skills, chat apps, keys, model, MCP servers, approvals, jobs and sessions",
		Find:    find,
		Read:    read,
		Options: options,
		Presets: []migrate.Preset{
			{Name: "full", Title: "Everything", Options: every()},
			{Name: "user-data", Title: "Everything but keys", Options: every("secret-settings", "provider-keys")},
		},
		Fields: []migrate.Field{{Name: workspaceField, Title: "Workspace folder",
			About: "Where its workspace instructions go, a folder of a project the agent works in.", Folder: true}},
		Running: running,
		Clean:   clean,
	}})
}

// Variable of the environment OpenClaw reads its folder from when it keeps it elsewhere
const stateVariable = "OPENCLAW_STATE_DIR"

// OpenClaw's folders: the one the profile's environment names, then those in the home folder, its current one first
func find(cfg *config.Config) []migrate.Place {
	var out []migrate.Place
	if named := strings.TrimSpace(cfg.Getenv(stateVariable)); named != "" {
		if path := fsx.ExpandFrom(named, cfg.Getenv); fsx.IsDir(path) {
			out = append(out, migrate.Place{Path: path, Label: "the folder of OpenClaw " + stateVariable + " names"})
		}
	}
	home := migrate.Home(cfg)
	for _, folder := range folders {
		path := filepath.Join(home, folder)
		if !fsx.IsDir(path) || slices.ContainsFunc(out, func(p migrate.Place) bool { return fsx.Resolved(p.Path) == fsx.Resolved(path) }) {
			continue
		}
		label := "the folder of OpenClaw"
		if folder != folders[0] {
			label = "the folder of OpenClaw under its earlier name"
		}
		out = append(out, migrate.Place{Path: path, Label: label})
	}
	return out
}

// Whether the folder is one OpenClaw keeps: one of its names, or one holding its settings
func kept(dir string) bool {
	if slices.Contains(folders, filepath.Base(dir)) {
		return true
	}
	return slices.ContainsFunc(settingsFiles, func(name string) bool { return fsx.IsFile(filepath.Join(dir, name)) })
}

// Longest a look for OpenClaw's processes may take
const probing = 5 * time.Second

// Output of a program asked about the processes of this computer, and whether it answered
func probe(ctx context.Context, name string, args ...string) (string, bool) {
	ctx, stop := context.WithTimeout(ctx, probing)
	defer stop()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = &out
	if err := cmd.Run(); err != nil {
		return out.String(), false
	}
	return out.String(), true
}

// Processes of OpenClaw running now: its gateway service, its programs, and node running one of its scripts
func running(ctx context.Context) []string {
	var found []string
	if runtime.GOOS == "windows" {
		for _, program := range []string{"openclaw.exe", "clawd.exe"} {
			if out, _ := probe(ctx, "tasklist", "/FI", "IMAGENAME eq "+program); strings.Contains(strings.ToLower(out), program) {
				found = append(found, "the process "+program)
			}
		}
		out, _ := probe(ctx, "powershell", "-NoProfile", "-Command", `Get-CimInstance Win32_Process -Filter "Name = 'node.exe'" | `+
			`Where-Object { $_.CommandLine -match "openclaw|clawd" } | Select-Object -First 1 -ExpandProperty ProcessId`)
		if pid := strings.TrimSpace(out); pid != "" {
			found = append(found, "node running OpenClaw, process "+pid)
		}
		return found
	}
	if out, _ := probe(ctx, "systemctl", "--user", "is-active", "openclaw-gateway.service"); strings.TrimSpace(out) == "active" {
		found = append(found, "the service openclaw-gateway")
	}
	var pids []string
	for _, args := range [][]string{{"-x", "openclaw"}, {"-x", "openclaw-gatewa"}, {"-x", "clawd"}, {"-f", `^(\S*/)?node(js)?\s.*(openclaw|clawd)`}} {
		if out, ok := probe(ctx, "pgrep", args...); ok {
			for _, pid := range strings.Fields(out) {
				if !slices.Contains(pids, pid) {
					pids = append(pids, pid)
				}
			}
		}
	}
	if len(pids) > 0 {
		found = append(found, "its processes "+strings.Join(pids, ", "))
	}
	return found
}

// What OpenClaw works with in its folder: todo lists, sessions, logs and memory of the folder and of each workspace in it
func state(dir string) []string {
	type candidate struct{ path, scope string }
	var candidates []candidate
	for _, name := range []string{"todo.json", "sessions", "logs"} {
		candidates = append(candidates, candidate{filepath.Join(dir, name), "its folder"})
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, entry := range entries {
			child := filepath.Join(dir, entry.Name())
			if strings.HasPrefix(entry.Name(), ".") || !fsx.IsDir(child) {
				continue
			}
			for _, name := range []string{"todo.json", "sessions", "logs", "memory"} {
				candidates = append(candidates, candidate{filepath.Join(child, name), entry.Name()})
			}
		}
	}
	var out []string
	for _, c := range candidates {
		if !fsx.Exists(c.path) {
			continue
		}
		rel, _ := filepath.Rel(dir, c.path)
		out = append(out, filepath.ToSlash(rel)+" in "+c.scope)
	}
	return out
}

// Renames OpenClaw's folder so neither OpenClaw nor an agent finds it again by mistake: to its name and .pre-migration, then dated, then
// numbered; nothing of it is removed, and renaming it back undoes it
func clean(_ context.Context, place migrate.Place, dry bool) (migrate.Cleaned, error) {
	dir := filepath.Clean(place.Path)
	if !fsx.IsDir(dir) {
		return migrate.Cleaned{}, fmt.Errorf("There is no folder %s.", fsx.Tilde(dir))
	}
	if !kept(dir) {
		return migrate.Cleaned{}, errors.New(fsx.Tilde(dir) + " is no folder OpenClaw keeps, so icebath leaves it as it is.")
	}
	base := filepath.Base(dir) + ".pre-migration"
	stamped := base + "-" + time.Now().Format("20060102")
	to := ""
	for n := 0; to == ""; n++ {
		name := base
		switch {
		case n == 1:
			name = stamped
		case n > 1:
			name = fmt.Sprintf("%s-%d", stamped, n)
		}
		if candidate := filepath.Join(filepath.Dir(dir), name); !fsx.Lexists(candidate) {
			to = candidate
		}
	}
	cleaned := migrate.Cleaned{To: to, Held: state(dir)}
	if dry {
		return cleaned, nil
	}
	return cleaned, os.Rename(dir, to)
}
