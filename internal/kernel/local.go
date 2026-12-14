package kernel

import (
	"cmp"
	"context"
	"net"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	appconfig "github.com/nickheyer/icebath/v2/internal/app/config"
	"github.com/nickheyer/icebath/v2/internal/client"
	"github.com/nickheyer/icebath/v2/internal/install"
	"github.com/nickheyer/icebath/v2/internal/profile"
	"github.com/nickheyer/icebath/v2/internal/server"
	serverv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

const (
	// localFloor is the shortest wait for a local server to become ready, used when the request wait setting is shorter.
	localFloor = 5 * time.Second
	// helloWait bounds the hello a terminal sends after it connects.
	helloWait = 5 * time.Second
)

// localServer finds the icebath server of this settings folder and connects window to it through client.Attach. It attaches to a
// ready server, waits for one that is starting, stopping, or being updated, has a server an older icebath left running replaced, and,
// when start is set (a window opens), asks the OS service manager to start an installed server service that is stopped. A server that
// keeps using processor time while it starts is waited for longer, and a profile a plugin runs on another computer is neither started
// nor attached to. It returns a nil connection when this process serves the terminal itself: nothing serves the folder and no service
// is installed or may be started (icebath never starts its own binary), or the local server refused this terminal or did not become
// ready in time, which said then explains. A terminal window that hosts the folder's sessions in its own process is attached to as a
// server is, and this process never attaches to itself while it hosts the folder. A join after the host this window followed stopped
// hosting never asks the service manager to start a stopped service, and does not wait for a server that is still stopping.
func (p *Program) localServer(ctx context.Context, window *client.Window, start bool) (conn *connect.Client, address, said string) {
	p.joinedHost(server.Identity{})
	if p.hosts() {
		return nil, "", ""
	}
	conn, verdict := client.Attach(ctx, p.Config.Dir(), window, client.Ensuring{
		Wait:      max(p.Config.GetDuration(appconfig.RequestWait), localFloor),
		Start:     start && !p.following(),
		Elsewhere: profile.RunsElsewhere(p.Config.In(window.Profile())),
		Retire:    p.daemon.Retire,
		Leaving:   p.following(),
	})
	switch {
	case conn != nil:
		p.joinedHost(verdict.Identity)
		return conn, localAddress(verdict.Identity.Address), ""
	case ctx.Err() != nil, verdict.Said == "":
		return nil, "", ""
	}
	log.Info().Str("state", verdict.State).Str("reason", verdict.Reason).Str("action", verdict.Action).
		Msg("This terminal uses its built-in server instead of the host of this settings folder")
	if verdict.Identity.Window && verdict.Reason == client.ReasonTicket && verdict.Why != nil {
		return nil, "", "The icebath window process " + strconv.Itoa(verdict.Identity.PID) + " that hosts this settings folder could not " +
			"be reached: " + verdict.Why.Error() + " This terminal serves its own sessions, and the sessions running there are read-only here."
	}
	return nil, "", verdict.Said + " This terminal uses its built-in server."
}

// opensWindow reports whether args, with launch flags already taken, open a window rather than run a command: no words at all, or only
// the choice of a session to resume or continue.
func opensWindow(args []string) bool {
	for i := 0; i < len(args); i++ {
		name, _, inline := strings.Cut(args[i], "=")
		switch name {
		case "-r", "--resume", "-c", "--continue":
			if !inline && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case "--no-restore-cwd":
		default:
			return false
		}
	}
	return true
}

// localAddress returns the URL a terminal on this machine reaches the local server at, using loopback for an unspecified listening host.
func localAddress(listening string) string {
	host, port, err := net.SplitHostPort(listening)
	if err != nil {
		return "http://" + listening
	}
	if ip := net.ParseIP(host); ip == nil || ip.IsUnspecified() {
		host = "127.0.0.1"
		if ip != nil && ip.To4() == nil {
			host = "::1"
		}
	}
	return "http://" + net.JoinHostPort(host, port)
}

// hello declares this terminal to the server behind conn, so the server lists it among the viewers of the sessions it shows and, for a
// window, sends it the requests a window answers, such as approvals. It returns the features the server named, or none when it did not
// answer.
func hello(ctx context.Context, conn *connect.Client, window bool, info ClientInfo) []string {
	declare := &serverv1.DeclareRequest{
		Client: &serverv1.Client{
			Name:    cmp.Or(info.Name, "icebath"),
			Version: cmp.Or(install.Running().Version, "unknown"),
		},
	}
	if window {
		declare.ServerRequests = proto.Bool(true)
		declare.Client.Kind = cmp.Or(info.Kind, "tui")
		if info.DesktopLocal {
			declare.DesktopLocal = proto.Bool(true)
		}
	} else if info.Kind != "" {
		declare.Client.Kind = info.Kind
	}
	asked, cancel := context.WithTimeout(ctx, helloWait)
	defer cancel()
	answered, err := serverv1connect.NewServerServiceClient(conn).Hello(asked, &serverv1.HelloRequest{Declare: declare})
	if err != nil {
		log.Debug().Err(err).Msg("The server did not take this terminal's hello")
		return nil
	}
	return answered.GetDeclared().GetFeatures()
}
