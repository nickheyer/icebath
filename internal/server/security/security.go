package security

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/spf13/cast"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/security"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverconfig "github.com/nickheyer/icebath/v2/internal/server/config"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

type checks struct{}

// Who can reach icebath server and with what: an address other computers reach over plain HTTP, and a password short enough to guess; and
// icebath still root in its container image once it started
func Register(host *security.Security) {
	host.Register(checks{})
}

func (checks) Checks(*config.Config) []security.Check {
	return []security.Check{
		{Name: "server.address", Title: "Server access", Global: true, Run: address},
		{Name: "server.password", Title: "Server password", Global: true, Run: password},
		{Name: "server.root", Title: "Container user", Global: true, Run: root},
	}
}

// Whether icebath runs as root in its container image once it started, rather than as the account of the image it becomes: kept root by
// the variable that asks it to, which a command run once may set but a container should not
func root(context.Context, *config.Config) ([]security.Finding, error) {
	if _, marked, _ := install.Marker(); !marked || os.Geteuid() != 0 {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "icebath is running as root in the container",
		About: "Agent commands and file tools have root access to the container and its mounts. A malicious prompt could change any of them. Files created in the data volume will also belong to root, preventing the regular container user from editing them.",
		Fix:   "Unset " + server.StayRoot + " in the container environment. Start the container as root (the default) so icebath can switch to its regular container user during startup."}
	if !config.Yes(os.Getenv(server.StayRoot)) {
		finding.Fix = "Start the container as root (the default) with permission to change user IDs. icebath will switch to its regular container user during startup."
	}
	return []security.Finding{finding}, nil
}

// Whether icebath server listens where other computers reach it: everything it serves crosses the network unencrypted, the password of
// the server and the keys of the HTTP API with it
func address(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	listen := cfg.GetString(serverconfig.Address)
	if !security.Listening(listen) {
		return nil, nil
	}
	written := strings.TrimSpace(cast.ToString(cfg.Written(serverconfig.Address)))
	_, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		port = serverconfig.Port
	}
	local := "127.0.0.1:" + port
	return []security.Finding{{Severity: security.High, Title: "The server accepts remote connections over unencrypted HTTP",
		About:   fmt.Sprintf("The server listens at %s. Anyone who can reach it can attempt to sign in, and intercepted traffic exposes the server password and API keys.", written),
		Fix:     "Set Address to " + local + " in /server. Use an SSH tunnel or HTTPS proxy for remote access.",
		Repairs: "Sets Address to " + local + ", allowing only local connections after a restart.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(serverconfig.Address, local); err != nil {
				return "", err
			}
			return "Address is " + local + ". Restart the server to apply the change.", nil
		}}}, nil
}

// Fewest kinds of character a password is made of that is no word or run
const varied = 6

// Whether the password apps connect with is short or plain enough to guess, as one set by hand may be
func password(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	token := cfg.GetString(serverconfig.Token)
	if token == "" || len(token) >= serverconfig.APIKeyLength && kinds(token) >= varied {
		return nil, nil
	}
	finding := security.Finding{Severity: security.Medium, Title: "The server password is easy to guess",
		About:   fmt.Sprintf("The server password has fewer than %d characters or too little variation, making it easier to guess.", serverconfig.APIKeyLength),
		Fix:     "Clear Password in /server to generate a strong password at the next start.",
		Repairs: "Generates a random 64-character password. Copy it from this computer's Server page to connect clients.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(serverconfig.Token, strs.Random(32)); err != nil {
				return "", err
			}
			return "A new password is ready in /server. Restart the server to use it.", nil
		}}
	if security.Listening(cfg.GetString(serverconfig.Address)) {
		finding.Severity = security.High
	}
	return []security.Finding{finding}, nil
}

// How many different characters the text is made of
func kinds(text string) int {
	seen := map[rune]bool{}
	for _, r := range text {
		seen[r] = true
	}
	return len(seen)
}
