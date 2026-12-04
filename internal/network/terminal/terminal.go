package terminal

import (
	"strings"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/terminal"
	"github.com/nickheyer/icebath/v2/pkg/httpx"
)

// Node.js's own switch for the order of a host's addresses, which every program running on it honours: Node itself, npm, npx and the
// MCP servers and tools written for it. No other program icebath starts honours a variable for it. Ssh is told on its command line
const nodeOrder = "--dns-result-order"

// The preference for IPv4 as the commands of a profile take it: no backends of its own
type registrant struct{}

// Has the programs icebath starts that honour a variable for it reach their hosts over IPv4 first while the process prefers it
func Register(host *terminal.Terminal) {
	host.Register(registrant{})
}

func (registrant) Backends() []terminal.Backend { return nil }

// NODE_OPTIONS with Node's order of addresses set to IPv4 first, kept beside the options the profile's environment gives it. None while
// IPv4 is not preferred, or while those options set an order of their own, which stands
func (registrant) Supplies(cfg *config.Config) map[string]string {
	options := strings.TrimSpace(cfg.Getenv("NODE_OPTIONS"))
	if !httpx.IPv4() || strings.Contains(options, nodeOrder) {
		return map[string]string{"NODE_OPTIONS": ""}
	}
	return map[string]string{"NODE_OPTIONS": strings.TrimSpace(options + " " + nodeOrder + "=ipv4first")}
}
