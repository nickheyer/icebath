package prompt

import (
	"context"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcptools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/tools"
	"github.com/lotekrelay/icebath/v2/internal/prompt"
)

// Register adds the profile's MCP servers to the session inventory.
func Register(registry *prompt.Registry, manager *mcptools.Servers) {
	registry.Register(inventory{manager: manager})
}

type inventory struct {
	manager *mcptools.Servers
}

// Sections adds nothing to the system prompt: the servers' tools describe themselves, and this registrant only reports server states.
func (inventory) Sections(context.Context, *prompt.Env) ([]prompt.Section, error) {
	return nil, nil
}

// Inventory lists the profile's MCP servers with their state, tool count and last error, read from the running pool without
// connecting anything.
func (i inventory) Inventory(_ context.Context, env *prompt.Env, into *prompt.Inventory) error {
	for _, status := range i.manager.Status(env.Config) {
		into.Servers = append(into.Servers, prompt.InventoryServer{Name: status.Name, Status: state(status), Tools: status.Tools,
			Error: mcp.Redact(status.Error)})
	}
	return nil
}

// state names a server's state the way the inventory does: connected, connecting, failed, disabled, or idle for a server that waits for
// its first use or a reconnect.
func state(status mcptools.Status) string {
	switch status.State {
	case "connected", "connecting", "failed", "disabled":
		return status.State
	}
	if status.NeedsAuth {
		return "failed"
	}
	return "idle"
}
