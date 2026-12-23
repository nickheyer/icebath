package terminal

import (
	"strings"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/pkg/httpx"
)

// nodeOrder is the Node.js flag honored by Node, npm, npx, and Node-based MCP tools; ssh receives its flag via CLI args.
const nodeOrder = "--dns-result-order"

// registrant injects IPv4-first DNS ordering into subprocess environments.
type registrant struct{}

// Register adds the network terminal environment provider.
func Register(host *terminal.Terminal) {
	host.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// Supplies sets NODE_OPTIONS with --dns-result-order=ipv4first when Prefer IPv4 is enabled, unless already specified.
func (registrant) Supplies(cfg *config.Config) map[string]string {
	options := strings.TrimSpace(cfg.Getenv("NODE_OPTIONS"))
	if !httpx.IPv4() || strings.Contains(options, nodeOrder) {
		return map[string]string{"NODE_OPTIONS": ""}
	}
	return map[string]string{"NODE_OPTIONS": strings.TrimSpace(options + " " + nodeOrder + "=ipv4first")}
}
