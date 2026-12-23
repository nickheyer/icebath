// Package migrate imports OpenClaw (and legacy ClawdBot/MoltBot) persona, memory, skills, channels, keys, models, MCP servers,
// approvals, cron jobs, and sessions.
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

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/migrate"
	"github.com/lotekrelay/icebath/v2/pkg/fsx"
)

// Name identifies OpenClaw in migration records and CLI commands.
const Name = "openclaw"

const title = "OpenClaw"

// Candidate OpenClaw state directory names under home, ordered from newest to oldest brand name.
var folders = []string{".openclaw", ".clawdbot", ".moltbot"}

// Form field name for specifying the destination directory for workspace instructions.
const workspaceField = "workspace"

// Ordered migration options for OpenClaw. Key-moving options have Keys: true.
var options = []migrate.Option{
	{ID: "soul", Title: "SOUL.md", About: "Persona imported as agent identity"},
	{ID: "workspace-agents", Title: "Workspace instructions", About: "AGENTS.md written to the workspace directory"},
	{ID: "memory", Title: "MEMORY.md", About: "MEMORY.md imported as agent notes"},
	{ID: "user-profile", Title: "USER.md", About: "USER.md imported as user notes"},
	{ID: "messaging-settings", Title: "Messaging settings", About: "Telegram allowlist and working directory"},
	{ID: "secret-settings", Title: "Allowlisted secrets", About: "Telegram bot token", Keys: true},
	{ID: "command-allowlist", Title: "Command allowlist", About: "Approved command patterns"},
	{ID: "skills", Title: "User skills", About: "Workspace skills scanned before import"},
	{ID: "tts-assets", Title: "TTS assets", About: "Archived TTS voice asset files"},
	{ID: "discord-settings", Title: "Discord settings", About: "Discord bot token and allowed users"},
	{ID: "slack-settings", Title: "Slack settings", About: "Slack tokens and allowed users"},
	{ID: "whatsapp-settings", Title: "WhatsApp settings", About: "WhatsApp allowed users"},
	{ID: "signal-settings", Title: "Signal settings", About: "Signal account, URL, and allowed users"},
	{ID: "provider-keys", Title: "Provider API keys", About: "Provider API keys into the profile .env", Keys: true},
	{ID: "model-config", Title: "Default model", About: "Default model selection"},
	{ID: "tts-config", Title: "TTS configuration", About: "TTS provider, voice, and model"},
	{ID: "shared-skills", Title: "Shared skills", About: "Shared skills across agents and user"},
	{ID: "daily-memory", Title: "Daily memory files", About: "Daily memory files imported as agent notes"},
	{ID: "archive", Title: "Archive unmapped docs", About: "Archived unmapped workspace files"},
	{ID: "mcp-servers", Title: "MCP servers", About: "MCP servers with secrets and keys"},
	{ID: "plugins-config", Title: "Plugins configuration", About: "Archived plugins and extensions config"},
	{ID: "cron-jobs", Title: "Scheduled tasks", About: "Scheduled tasks imported paused"},
	{ID: "hooks-config", Title: "Hooks and webhooks", About: "Archived hooks configuration"},
	{ID: "agent-config", Title: "Agent defaults", About: "Thinking effort, timeout, compaction, timezone, and sandbox"},
	{ID: "gateway-config", Title: "Gateway configuration", About: "Archived gateway configuration"},
	{ID: "session-config", Title: "Session configuration", About: "Archived session configuration"},
	{ID: "full-providers", Title: "Full model providers", About: "Custom model providers and base URLs"},
	{ID: "deep-channels", Title: "Deep channel configuration", About: "Matrix, Mattermost, IRC, and additional channels"},
	{ID: "browser-config", Title: "Browser configuration", About: "Attached browser CDP URL and settings"},
	{ID: "tools-config", Title: "Tools configuration", About: "Command timeout and web search key"},
	{ID: "approvals-config", Title: "Approval rules", About: "Approval mode and rules"},
	{ID: "memory-backend", Title: "Memory backend", About: "Archived memory backend configuration"},
	{ID: "skills-config", Title: "Skills registry", About: "Archived skills registry configuration"},
	{ID: "ui-identity", Title: "UI and identity", About: "Archived UI and identity configuration"},
	{ID: "logging-config", Title: "Logging and diagnostics", About: "Archived logging and diagnostics settings"},
	{ID: "sessions", Title: "Sessions", About: "Conversations imported as sessions"},
}

// every returns all option IDs excluding leave.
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
		About:   "persona, memory, skills, chat apps, keys, model, MCP servers, approvals, jobs, and sessions",
		Find:    find,
		Read:    read,
		Options: options,
		Presets: []migrate.Preset{
			{Name: "full", Title: "Everything", Options: every()},
			{Name: "user-data", Title: "Everything but keys", Options: every("secret-settings", "provider-keys")},
		},
		Fields: []migrate.Field{{Name: workspaceField, Title: "Workspace folder",
			About: "Target project directory for workspace AGENTS.md instructions.", Folder: true}},
		Running: running,
		Clean:   clean,
	}})
}

// Environment variable overriding the OpenClaw state directory path.
const stateVariable = "OPENCLAW_STATE_DIR"

// find locates OpenClaw state directories from OPENCLAW_STATE_DIR and home directory candidates.
func find(cfg *config.Config) []migrate.Place {
	var out []migrate.Place
	if named := strings.TrimSpace(cfg.Getenv(stateVariable)); named != "" {
		if path := fsx.ExpandFrom(named, cfg.Getenv); fsx.IsDir(path) {
			out = append(out, migrate.Place{Path: path, Label: "OpenClaw directory from " + stateVariable})
		}
	}
	home := migrate.Home(cfg)
	for _, folder := range folders {
		path := filepath.Join(home, folder)
		if !fsx.IsDir(path) || slices.ContainsFunc(out, func(p migrate.Place) bool { return fsx.Resolved(p.Path) == fsx.Resolved(path) }) {
			continue
		}
		label := "OpenClaw state directory"
		if folder != folders[0] {
			label = "OpenClaw state directory (legacy name)"
		}
		out = append(out, migrate.Place{Path: path, Label: label})
	}
	return out
}

// kept reports whether dir looks like an OpenClaw state directory.
func kept(dir string) bool {
	if slices.Contains(folders, filepath.Base(dir)) {
		return true
	}
	return slices.ContainsFunc(settingsFiles, func(name string) bool { return fsx.IsFile(filepath.Join(dir, name)) })
}

// Timeout for process detection commands.
const probing = 5 * time.Second

// probe executes a process-inspection command with a short timeout and returns stdout and success.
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

// running lists active OpenClaw services and processes.
func running(ctx context.Context) []string {
	var found []string
	if runtime.GOOS == "windows" {
		for _, program := range []string{"openclaw.exe", "clawd.exe"} {
			if out, _ := probe(ctx, "tasklist", "/FI", "IMAGENAME eq "+program); strings.Contains(strings.ToLower(out), program) {
				found = append(found, "process "+program)
			}
		}
		out, _ := probe(ctx, "powershell", "-NoProfile", "-Command", `Get-CimInstance Win32_Process -Filter "Name = 'node.exe'" | `+
			`Where-Object { $_.CommandLine -match "openclaw|clawd" } | Select-Object -First 1 -ExpandProperty ProcessId`)
		if pid := strings.TrimSpace(out); pid != "" {
			found = append(found, "node running OpenClaw (PID "+pid+")")
		}
		return found
	}
	if out, _ := probe(ctx, "systemctl", "--user", "is-active", "openclaw-gateway.service"); strings.TrimSpace(out) == "active" {
		found = append(found, "systemd service openclaw-gateway")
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
		found = append(found, "processes "+strings.Join(pids, ", "))
	}
	return found
}

// state lists runtime state paths (todos, sessions, logs, memory) inside an OpenClaw directory.
func state(dir string) []string {
	type candidate struct{ path, scope string }
	var candidates []candidate
	for _, name := range []string{"todo.json", "sessions", "logs"} {
		candidates = append(candidates, candidate{filepath.Join(dir, name), "root"})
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

// clean archives an OpenClaw state directory by renaming it with a .pre-migration suffix so nothing is deleted.
func clean(_ context.Context, place migrate.Place, dry bool) (migrate.Cleaned, error) {
	dir := filepath.Clean(place.Path)
	if !fsx.IsDir(dir) {
		return migrate.Cleaned{}, fmt.Errorf("Directory %s does not exist.", fsx.Tilde(dir))
	}
	if !kept(dir) {
		return migrate.Cleaned{}, errors.New(fsx.Tilde(dir) + " is not an OpenClaw directory; leaving it untouched.")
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
