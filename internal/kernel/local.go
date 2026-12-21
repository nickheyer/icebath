package kernel

import (
	"cmp"
	"context"
	"net"
	"slices"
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
	// The settings folder's server is found through this user's runtime folder.
	p.pr.Runtime()
	conn, verdict, release := client.Attach(ctx, p.Config.Dir(), window, client.Ensuring{
		Wait:      max(p.Config.GetDuration(appconfig.RequestWait), localFloor),
		Start:     start && !p.following(),
		Elsewhere: profile.RunsElsewhere(p.Config.In(window.Profile())),
		Retire:    p.daemon.Retire,
		Leaving:   p.following(),
		// Logs are kept from the moment this process waits on the server, which can take minutes.
		Waiting: p.lg.Upkeep,
	})
	switch {
	case conn != nil:
		p.keepJoin(release)
		p.joinedHost(verdict.Identity)
		return conn, localAddress(verdict.Identity.Address), ""
	case ctx.Err() != nil, verdict.Said == "":
		return nil, "", ""
	}
	log.Info().Str("state", verdict.State).Str("reason", verdict.Reason).Str("action", verdict.Action).
		Msg("This terminal uses its built-in server instead of the host of this settings folder")
	if verdict.Identity.Window && verdict.Reason == client.ReasonTicket && verdict.Why != nil {
		return nil, "", "The icebath window process " + strconv.Itoa(verdict.Identity.PID) + " that hosts this settings folder could not " +
			"be reached: " + verdict.Why.Error() + " This terminal serves its own sessions, and the sessions running there are " +
			"read-only here."
	}
	return nil, "", verdict.Said + " This terminal uses its built-in server."
}

// opensWindow reports whether args, with launch flags already taken into Given, open a window rather than run a CLI command.
func opensWindow(args []string) bool {
	return len(args) == 0
}

// opens reports, before any of them runs, whether args open a window, directly or through a command that opens a window on a session
// it picks.
func (p *Program) opens(args []string) bool {
	rest, _ := p.ln.Take(args)
	return opensWindow(rest) || p.ssc.Opens(rest)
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

// helloResult holds the features the server named in answer to a hello and the request kinds it sends this window.
type helloResult struct {
	Features           []string
	NegotiatedRequests []string
}

// handles reports whether the server that answered the hello sends this window requests of kind. It does for exactly the negotiated
// kinds, which the server offers and the window declared.
func (h helloResult) handles(kind string) bool {
	return slices.Contains(h.NegotiatedRequests, kind)
}

// windowClientInfo returns the frontend's declared ClientInfo with the doctor and status request kinds added for the asks the
// frontend answers.
func (p *Program) windowClientInfo() ClientInfo {
	return windowInfo(p.clientInfo(), doctorChecks(p.front) != nil, statusSections(p.front) != nil)
}

// windowInfo returns info with the doctor and status request kinds added to an explicit HandledRequests list when the window answers
// doctor checks or status sections, which the harness answers for the frontend and the frontend does not list itself. They go first,
// so a list cut to the most entries the server takes still holds them.
func windowInfo(info ClientInfo, doctor, status bool) ClientInfo {
	if len(info.HandledRequests) == 0 {
		return info
	}
	var answered []string
	if doctor {
		answered = append(answered, server.RequestDoctor)
	}
	if status {
		answered = append(answered, server.RequestStatus)
	}
	info.HandledRequests = slices.Concat(answered, info.HandledRequests)
	return info
}

// capabilities returns the entries of items the server takes as capability identifiers, trimmed and lowercased, in order, without
// blanks or duplicates, and at most server.CapabilitiesMost of them. Each entry left out is logged, so a malformed entry costs the
// frontend that entry and never its whole declaration, which would cost the window every prompt and approval.
func capabilities(field string, items []string) []string {
	var out []string
	for _, item := range items {
		key := strings.ToLower(strings.TrimSpace(item))
		if key == "" || slices.Contains(out, key) {
			continue
		}
		if problem := server.CapabilityProblem(key); problem != "" {
			log.Warn().Str("field", field).Str("entry", item).Str("problem", problem).
				Msg("Frontend capability is not one the server takes, declaring the others without it")
			continue
		}
		if len(out) == server.CapabilitiesMost {
			log.Warn().Str("field", field).Int("most", server.CapabilitiesMost).
				Msg("Frontend declares more capabilities than the server takes, declaring the first ones")
			break
		}
		out = append(out, key)
	}
	return out
}

// hello declares this terminal to the server behind conn, so the server lists it among the viewers of the sessions it shows and, for a
// window, sends it the requests a window answers, such as approvals, and offers it what its client features name. A command is not
// the frontend, so it declares no requests and no client features. It returns the server features and request kinds negotiated, or
// an empty result when the server did not answer.
func hello(ctx context.Context, conn *connect.Client, window bool, info ClientInfo) helloResult {
	declare := &serverv1.DeclareRequest{Client: clientLabel(info, window)}
	if window {
		declare.ServerRequests = proto.Bool(true)
		if info.DesktopLocal {
			declare.DesktopLocal = proto.Bool(true)
		}
		if len(info.HandledRequests) > 0 {
			// A frontend that names the kinds it handles is held to them, also when the server takes none of them: it handles none.
			if reqs := capabilities("handled_requests", info.HandledRequests); len(reqs) > 0 {
				declare.HandledRequests = reqs
			} else {
				declare.ServerRequests = proto.Bool(false)
			}
		}
		declare.ClientFeatures = capabilities("client_features", info.ClientFeatures)
	}
	say := func() (*serverv1.HelloResponse, error) {
		asked, cancel := context.WithTimeout(ctx, helloWait)
		defer cancel()
		return serverv1connect.NewServerServiceClient(conn).Hello(asked, &serverv1.HelloRequest{Declare: declare})
	}
	answered, err := say()
	if connect.CodeOf(err) == connect.CodeInvalidArgument {
		// Retry without the display label if the server rejected it so the window still receives
		// server requests like approval prompts with its declared capabilities preserved.
		log.Warn().Err(err).Str("name", declare.GetClient().GetName()).
			Msg("Server rejected client label, retrying declaration without label")
		declare.Client = nil
		answered, err = say()
	}
	switch {
	case err != nil && window:
		log.Warn().Err(err).Msg("Server rejected window Hello, so session approvals and prompts cannot reach this window")
		return helloResult{}
	case err != nil:
		log.Debug().Err(err).Msg("Server rejected terminal Hello")
		return helloResult{}
	}
	declared := answered.GetDeclared()
	return helloResult{
		Features:           declared.GetFeatures(),
		NegotiatedRequests: declared.GetNegotiatedRequests(),
	}
}

// clientLabel builds the server declaration label from info (defaulting Name to "icebath" and
// Version to this build's version). Non-window commands declare kind "cli", while windows keep
// the frontend's kind (empty when undeclared). Invalid labels are sanitized via Fit and logged so
// the server does not reject the declaration.
func clientLabel(info ClientInfo, window bool) *serverv1.Client {
	kind := "cli"
	if window {
		kind = info.Kind
	}
	label := server.Client{
		Name:    cmp.Or(info.Name, "icebath"),
		Kind:    kind,
		Version: cmp.Or(info.Version, install.Running().Version, "unknown"),
	}
	if problem := server.ClientProblem(label); problem != "" {
		fitted := label.Fit()
		log.Warn().Str("problem", problem).Str("name", label.Name).Str("kind", label.Kind).Str("version", label.Version).
			Str("declared_name", fitted.Name).Str("declared_kind", fitted.Kind).Str("declared_version", fitted.Version).
			Msg("Frontend client label is invalid, declaring sanitized label instead")
		label = fitted
	}
	return &serverv1.Client{Name: label.Name, Kind: label.Kind, Version: label.Version}
}
