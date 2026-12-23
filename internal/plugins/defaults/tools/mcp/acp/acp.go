package acp

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/acp"
	"github.com/lotekrelay/icebath/v2/internal/config"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	protocol "github.com/lotekrelay/icebath/v2/pkg/acp"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Register wires editor-supplied MCP servers into the ACP registry.
func Register(registry *acp.Registry, manager *tools.Servers) {
	registry.Register(servers{manager: manager})
}

type servers struct {
	manager *tools.Servers
}

// Options returns nil because ACP-lent MCP servers expose no per-session options.
func (servers) Options(*config.Config, *sessionsv1.Session) []acp.Option { return nil }

// entry converts an ACP MCPServer definition into a profile server config map.
func entry(server protocol.MCPServer) map[string]any {
	named := func(pairs []protocol.Named) map[string]any {
		out := map[string]any{}
		for _, pair := range pairs {
			if name := strings.TrimSpace(pair.Name); name != "" {
				out[name] = pair.Value
			}
		}
		return out
	}
	switch kind := strings.ToLower(strings.TrimSpace(server.Type)); {
	case kind == "http" || kind == "sse":
		if strings.TrimSpace(server.URL) == "" {
			return nil
		}
		out := map[string]any{mcpconfig.URL: strings.TrimSpace(server.URL)}
		if headers := named(server.Headers); len(headers) > 0 {
			out["headers"] = headers
		}
		if kind == "sse" {
			out["transport"] = "sse"
		}
		return out
	case strings.TrimSpace(server.Command) != "":
		out := map[string]any{mcpconfig.Command: server.Command}
		if len(server.Args) > 0 {
			args := make([]any, len(server.Args))
			for i, arg := range server.Args {
				args[i] = arg
			}
			out["args"] = args
		}
		if env := named(server.Env); len(env) > 0 {
			out["env"] = env
		}
		return out
	}
	return nil
}

// lent converts editor-supplied MCP servers into a map keyed by server name.
func lent(handed []protocol.MCPServer) map[string]any {
	out := map[string]any{}
	for _, server := range handed {
		if name := strings.TrimSpace(server.Name); name != "" {
			if set := entry(server); set != nil {
				out[name] = set
			}
		}
	}
	return out
}

// Settings returns session config pointing to the lent server key, or nil to clear previous lent servers.
func (s servers) Settings(cfg *config.Config, cwd string, handed []protocol.MCPServer) map[string]any {
	if key := tools.LentKey(cfg.Profile(), cwd, lent(handed)); key != "" {
		return map[string]any{mcpconfig.Lent: key}
	}
	return map[string]any{mcpconfig.Lent: nil}
}

// Lend connects editor-supplied MCP servers for cwd and returns a loan handle.
func (s servers) Lend(cfg *config.Config, cwd string, handed []protocol.MCPServer) acp.Loan {
	if loan := s.manager.Lend(cfg, cwd, lent(handed)); loan != nil {
		return loan
	}
	return nil
}
