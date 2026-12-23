package tools

import (
	"fmt"
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/mcp"
	mcpconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/mcp/config"
)

// Ways a server is reached, which Reconnect moves it between.
const (
	// ByCommand runs the server as a command on the server's computer.
	ByCommand = "command"
	// ByAddress reaches the server at an address, with no OAuth sign-in.
	ByAddress = "address"
	// BySignin reaches the server at an address it signs in to with OAuth.
	BySignin = "signin"
)

// Reconnecting says how a server is reached after Reconnect.
type Reconnecting struct {
	// ByCommand, ByAddress or BySignin.
	Way string
	// The command and its arguments, for ByCommand.
	Command string
	Args    []string
	// The address, for ByAddress and BySignin.
	URL string
}

// Reconnect changes how the server name of cfg's profile is reached, and saves the change as Save saves, returning what it refuses. The
// fields only the other way uses go (mcpconfig.Only): a server that moves to a command keeps no address, headers or sign-in settings, and
// one that moves to an address keeps no command, arguments, variables or folder. An address with no OAuth sign-in drops the sign-in
// method and its settings, and one with OAuth sign-in signs in with OAuth.
func (m *Servers) Reconnect(cfg *config.Config, name string, r Reconnecting) ([]string, error) {
	stored := m.Stored(cfg, name)
	if stored == nil {
		if _, bundled := m.bundled(cfg, name); bundled {
			return nil, fmt.Errorf("MCP server %s comes with an extension, which decides how it is reached.", name)
		}
		return nil, fmt.Errorf("No MCP server named %q exists. Send /mcp to list this profile's servers.", name)
	}
	settings := cloneDeep(stored)
	switch r.Way {
	case ByCommand:
		command := strings.TrimSpace(r.Command)
		if command == "" {
			return nil, fmt.Errorf("Give the command that starts %s on the server's computer.", name)
		}
		for _, key := range mcpconfig.Only(true) {
			delete(settings, key)
		}
		settings[mcpconfig.Command] = command
		delete(settings, mcpconfig.Args)
		if len(r.Args) > 0 {
			settings[mcpconfig.Args] = anyList(r.Args)
		}
	case ByAddress, BySignin:
		link := strings.TrimSpace(r.URL)
		if lower := strings.ToLower(link); !strings.HasPrefix(lower, "https://") && !strings.HasPrefix(lower, "http://") {
			return nil, fmt.Errorf("The address %s does not start with http:// or https://.", mcp.Redact(link))
		}
		for _, key := range mcpconfig.Only(false) {
			delete(settings, key)
		}
		settings[mcpconfig.URL] = link
		if r.Way == BySignin {
			settings[mcpconfig.Auth] = "oauth"
		} else {
			delete(settings, mcpconfig.Auth)
			delete(settings, mcpconfig.OAuth)
		}
	default:
		return nil, fmt.Errorf("A server is reached by %s, %s or %s, not %q.", ByCommand, ByAddress, BySignin, r.Way)
	}
	return m.Save(cfg, name, settings)
}
