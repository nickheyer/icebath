package security

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/spf13/cast"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/security"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	"github.com/lotekrelay/icebath/v2/pkg/proc"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

type checks struct{}

// Register adds security checks for unencrypted remote listen addresses, weak server passwords, and root container execution.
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

// root warns when a container runs as root instead of switching to the container image user.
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

// address warns when the server listens on a non-loopback address over unencrypted HTTP. Its repair saves server.address on this
// computer's loopback address, which helps only where that setting decides the address. It never does in a container, since clients
// reach a container through the network the container runs in, nor while the server's environment gives the address
// (serverconfig.AddressVariable), nor while an administrator or a package manager sets it. Each of those findings says where the
// address is changed instead.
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
	finding := security.Finding{Severity: security.High, Title: "The server accepts remote connections over unencrypted HTTP",
		About: fmt.Sprintf("The server listens at %s. Anyone who can reach it can attempt to sign in, and intercepted traffic exposes "+
			"the server password and API keys.", written)}
	_, setting, _ := cfg.Setting(serverconfig.Address)
	source, variable := cfg.Source(setting)
	locked := cfg.Lock(serverconfig.Address)
	switch {
	case proc.Contained():
		finding.Fix = "In a container, publish the port only on your computer's loopback address (docker run -p " + local + ":" + port +
			"), and use an SSH tunnel or HTTPS proxy for remote access. A container on your computer's own network listens at " + local +
			" instead."
	case source == config.FromEnvironment:
		finding.Fix = "Set " + variable + " to " + local + " where the server starts, or remove it so " + serverconfig.Address +
			" applies. Use an SSH tunnel or HTTPS proxy for remote access."
	case locked != nil:
		finding.Fix = "Give the server the address " + local + ". Use an SSH tunnel or HTTPS proxy for remote access. " + locked.Reason()
	default:
		finding.Fix = "Set " + serverconfig.Address + " to " + local + ". Use an SSH tunnel or HTTPS proxy for remote access."
		finding.Setting = serverconfig.Address
		finding.Repairs = "Sets " + serverconfig.Address + " to " + local + ". Once the server starts again, it takes connections from " +
			"this computer only."
		finding.Repair = func(context.Context) (string, error) {
			if err := cfg.Set(serverconfig.Address, local); err != nil {
				return "", err
			}
			return "The server address is " + local + ". Restart the server to apply the change.", nil
		}
	}
	return []security.Finding{finding}, nil
}

// password warns when the server password is easy to guess (server.Weak). The environment the server starts in may give the password
// (serverconfig.TokenVariable), and an administrator or a package manager may set it: then no repair can change it, and the finding
// says where it is changed instead. A saved password is repaired by saving a random one.
func password(_ context.Context, cfg *config.Config) ([]security.Finding, error) {
	token := cfg.GetString(serverconfig.Token)
	if token == "" || !server.Weak(token) {
		return nil, nil
	}
	strong := fmt.Sprintf("at least %d characters with at least %d different ones", serverconfig.APIKeyLength, server.Varied)
	finding := security.Finding{Severity: security.Medium, Title: "The server password is easy to guess",
		About: fmt.Sprintf("The server password has fewer than %d characters or fewer than %d different characters, so it is easier to "+
			"guess.", serverconfig.APIKeyLength, server.Varied)}
	if security.Listening(cfg.GetString(serverconfig.Address)) {
		finding.Severity = security.High
	}
	_, setting, _ := cfg.Setting(serverconfig.Token)
	source, variable := cfg.Source(setting)
	locked := cfg.Lock(serverconfig.Token)
	switch {
	case source == config.FromEnvironment:
		finding.About += " " + variable + " in the server's environment sets it, and a saved password applies only once " + variable +
			" is removed."
		finding.Fix = "Give the server a password of " + strong + ", or remove " + variable + " so the server takes its saved password " +
			"or generates a strong one at its next start."
		if locked != nil {
			finding.Fix += " " + locked.Reason()
		}
		return []security.Finding{finding}, nil
	case locked != nil:
		finding.Fix = "Give the server a password of " + strong + ". " + locked.Reason()
		return []security.Finding{finding}, nil
	}
	finding.Setting = serverconfig.Token
	finding.Fix = "Send /security fix server.password to save a strong random password, or reset " + serverconfig.Token + " so the " +
		"server generates a strong password at its next start."
	finding.Repairs = "Saves a random 64-character password. The server takes it once it starts again, and /server shows it."
	finding.Repair = func(context.Context) (string, error) {
		if err := server.SavePassword(cfg, strs.Random(32)); err != nil {
			return "", err
		}
		return "A new password is saved. Restart the server to use it, and /server shows it once the server runs.", nil
	}
	return []security.Finding{finding}, nil
}
