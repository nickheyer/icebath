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
		{Name: "server.address", Title: "Who can reach the server", Global: true, Run: address},
		{Name: "server.password", Title: "The server password", Global: true, Run: password},
		{Name: "server.root", Title: "Root in the container image", Global: true, Run: root},
	}
}

// Whether icebath runs as root in its container image once it started, rather than as the account of the image it becomes: kept root by
// the variable that asks it to, which a command run once may set but a container should not
func root(context.Context, *config.Config) ([]security.Finding, error) {
	if _, marked, _ := install.Marker(); !marked || os.Geteuid() != 0 {
		return nil, nil
	}
	finding := security.Finding{Severity: security.High, Title: "icebath runs as root in its container image",
		About: "The agent's commands and the tools that write files run with every right in the container and on what the container was " +
			"given, so a prompt that tricks the agent changes all of it, and what icebath writes in the data volume is root's, which the " +
			"account of the image can't change later.",
		Fix: "Unset " + server.StayRoot + " in the container's environment, and start the container as root, the default, so icebath " +
			"becomes the account of the image as it starts."}
	if !config.Yes(os.Getenv(server.StayRoot)) {
		finding.Fix = "Start the container as root, the default, with its rights to change ids, so icebath becomes the account of the image " +
			"as it starts."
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
	return []security.Finding{{Severity: security.High, Title: "The server answers other computers over plain HTTP",
		About: fmt.Sprintf("icebath server listens at %s, so every computer that reaches it can try passwords, and the password of the "+
			"server and the keys of the HTTP API cross the network unencrypted, where others on it can read them.", written),
		Fix: "Set Address to " + local + " in /server, and reach the server from other computers through an SSH tunnel, or a proxy " +
			"that adds HTTPS.",
		Repairs: "Sets Address to " + local + ", so only this computer reaches the server once it starts again.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(serverconfig.Address, local); err != nil {
				return "", err
			}
			return "Address is " + local + " now. Start the server again for it to take hold.", nil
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
		About: fmt.Sprintf("The password apps connect with is shorter than %d characters or made of few of them, so it is guessed "+
			"in little time by whoever reaches the server.", serverconfig.APIKeyLength),
		Fix:     "Clear Password in /server, and icebath makes a long one the next time the server starts.",
		Repairs: "Sets a new password of 64 random characters. Apps that connect take it from the Server page of this computer.",
		Repair: func(context.Context) (string, error) {
			if err := cfg.Set(serverconfig.Token, strs.Random(32)); err != nil {
				return "", err
			}
			return "The server has a new password, which takes hold as it starts again. Apps connect with it from /server.", nil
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
