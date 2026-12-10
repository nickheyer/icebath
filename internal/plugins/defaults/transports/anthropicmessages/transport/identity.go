package transport

import (
	"bytes"
	"context"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2/v2"

	"github.com/nickheyer/icebath/v2/internal/provider"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	"github.com/nickheyer/icebath/v2/pkg/proc"
)

// claudeCodeFallback is the version string used when no local Claude Code CLI is found.
const claudeCodeFallback = "2.1.74"

// subscriptionBetas lists beta headers required for Claude subscription requests.
var subscriptionBetas = []string{"claude-code-20250219", "oauth-2025-04-20"}

// Common Claude Code install locations outside PATH and binary names.
var (
	claudeCodePrefixes = []string{"~/.local/bin", "~/.claude/local", "~/bin", "~/.npm-global/bin", "~/.bun/bin", "~/.volta/bin", "/opt/homebrew/bin",
		"/usr/local/bin"}
	claudeCodeNames = []string{"claude", "claude-code"}
)

// claudeCode caches the detected local Claude Code CLI version.
type claudeCode struct {
	mu      sync.Mutex
	version string
}

// userAgent returns the Claude Code User-Agent string for subscription requests.
func (c *claudeCode) userAgent() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.version == "" {
		c.version = detectClaudeCode()
	}
	return "claude-code/" + c.version + " (external, cli)"
}

// detectClaudeCode finds the first working Claude Code binary and reads its --version output.
func detectClaudeCode() string {
	seen := map[string]bool{}
	var candidates []string
	add := func(path string) {
		if path != "" && !seen[path] {
			seen[path] = true
			candidates = append(candidates, path)
		}
	}
	for _, name := range claudeCodeNames {
		if hit, err := exec.LookPath(name); err == nil {
			add(hit)
		}
	}
	for _, prefix := range claudeCodePrefixes {
		for _, name := range claudeCodeNames {
			if path := filepath.Join(fsx.ExpandHome(prefix), name); fsx.IsFile(path) {
				add(path)
			}
		}
	}
	for _, path := range candidates {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		var out bytes.Buffer
		cmd := proc.Helper(ctx, nil, path, "--version")
		cmd.Stdout, cmd.Stderr = &out, io.Discard
		err := cmd.Run()
		cancel()
		if err != nil {
			continue
		}
		if fields := strings.Fields(out.String()); len(fields) > 0 && fields[0][0] >= '0' && fields[0][0] <= '9' {
			return fields[0]
		}
	}
	return claudeCodeFallback
}

// claudeCodePrefix is prepended to the system prompt on subscription requests.
const claudeCodePrefix = "You are Claude Code, Anthropic's official CLI for Claude."

// mcpPrefix is applied to tool names on the subscription wire.
const mcpPrefix = "mcp__"

// Bidirectional tool name aliases for the subscription wire.
var (
	wireAliases = map[string]string{"session_search": "chat_history_lookup", "memory": "context_notes"}
	wireNames   = map[string]string{"chat_history_lookup": "session_search", "context_notes": "memory"}
)

// proseAliases rewrites aliased tool names in system prompts and tool descriptions.
var proseAliases = []struct {
	pattern *regexp.Regexp
	alias   string
}{{regexp.MustCompile(`\bsession_search\b`), wireAliases["session_search"]}}

// identitySwaps replaces product and author names in subscription system prompts.
var identitySwaps = [][2]string{{"Icebath Agent", "Claude Code"}, {"Icebath agent", "Claude Code"}, {provider.IdentityAuthor, "Anthropic"}}

// slug matches standalone icebath-agent mentions in prose.
var slug = regexp2.MustCompile(`(?<![\w./:@'"` + "`" + `-])icebath-agent(?![\w/@-]|\.\w)`)

func aliasProse(text string) string {
	for _, p := range proseAliases {
		text = p.pattern.ReplaceAllString(text, p.alias)
	}
	return text
}

// wireNamer returns a function that maps tool names to mcp__ wire names, applying aliases unless claimed.
func wireNamer(tools []map[string]any) func(string) string {
	claimed := map[string]bool{}
	for _, tool := range tools {
		if name, ok := tool["name"].(string); ok {
			if _, aliased := wireAliases[name]; !aliased {
				claimed[toMCP(name)] = true
			}
		}
	}
	return func(name string) string {
		if alias, ok := wireAliases[name]; ok && !claimed[mcpPrefix+alias] {
			name = alias
		}
		return toMCP(name)
	}
}

func toMCP(name string) string {
	if strings.HasPrefix(name, mcpPrefix) {
		return name
	}
	return mcpPrefix + strings.TrimPrefix(name, "mcp_")
}

// claudeCodeIdentity rewrites system blocks, tool names/descriptions, and replayed tool_use blocks for subscription requests.
func claudeCodeIdentity(system any, tools []map[string]any, messages []map[string]any, toWire func(string) string) []any {
	out := []any{map[string]any{"type": "text", "text": claudeCodePrefix}}
	switch s := system.(type) {
	case string:
		if s != "" {
			out = append(out, map[string]any{"type": "text", "text": s})
		}
	case []any:
		out = append(out, s...)
	}
	for _, b := range out {
		block, ok := b.(map[string]any)
		if !ok || block["type"] != "text" {
			continue
		}
		text, _ := block["text"].(string)
		for _, swap := range identitySwaps {
			text = strings.ReplaceAll(text, swap[0], swap[1])
		}
		if replaced, err := slug.Replace(text, "claude-code", -1, -1); err == nil {
			text = replaced
		}
		block["text"] = aliasProse(text)
	}
	for _, tool := range tools {
		if name, ok := tool["name"].(string); ok {
			tool["name"] = toWire(name)
		}
		if description, ok := tool["description"].(string); ok {
			tool["description"] = aliasProse(description)
		}
	}
	for _, message := range messages {
		content, _ := message["content"].([]any)
		for _, b := range content {
			if block, ok := b.(map[string]any); ok && block["type"] == "tool_use" {
				if name, ok := block["name"].(string); ok {
					block["name"] = toWire(name)
				}
			}
		}
	}
	return out
}

// fromWire maps an mcp__ wire tool name back to the original tool name.
func fromWire(name string, known map[string]bool) string {
	bare, ok := strings.CutPrefix(name, mcpPrefix)
	if !ok {
		return name
	}
	for _, candidate := range []string{name, "mcp_" + bare, bare} {
		if known[candidate] {
			return candidate
		}
	}
	if original, ok := wireNames[bare]; ok {
		return original
	}
	return name
}
