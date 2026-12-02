package acp

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/acp"
	"github.com/nickheyer/icebath/v2/internal/config"
	mcpconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	protocol "github.com/nickheyer/icebath/v2/pkg/acp"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// The MCP servers a code editor hands the sessions it follows are connected for those sessions, and held connected while the editor
// follows them
func Register(registry *acp.Registry, manager *tools.Manager) {
	registry.Register(servers{manager: manager})
}

type servers struct {
	manager *tools.Manager
}

// The servers bring nothing a person sets on a session
func (servers) Options(*config.Config, *sessionsv1.Session) []acp.Option { return nil }

// A server an editor hands a session as a server of the settings is set up: one started as a program with its arguments and
// environment, or one reached at an address with its headers. Nil for one that names neither a program nor an address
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

// The servers an editor hands a session, by name, each as a server of the settings is set up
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

// The settings that point a session that works in the folder at the servers lent it, under the key the sessions keep lent servers by:
// what the servers are, with the secrets an editor hands them, is held apart and never kept. With no servers nothing is under the key,
// which takes back what was handed before
func (s servers) Settings(cfg *config.Config, cwd string, handed []protocol.MCPServer) map[string]any {
	if key := tools.LentKey(cfg.Profile(), cwd, lent(handed)); key != "" {
		return map[string]any{mcpconfig.Lent: key}
	}
	return map[string]any{mcpconfig.Lent: nil}
}

// Connects the servers an editor hands the sessions that work in the folder, and holds them connected until they are let go of
func (s servers) Lend(cfg *config.Config, cwd string, handed []protocol.MCPServer) acp.Loan {
	if loan := s.manager.Lend(cfg, cwd, lent(handed)); loan != nil {
		return loan
	}
	return nil
}
