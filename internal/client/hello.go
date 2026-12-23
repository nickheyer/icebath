package client

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/install"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

// helloWait bounds each hello a client sends.
const helloWait = 5 * time.Second

// Info is what a window declares about itself in its hello.
type Info struct {
	// Label of the client program: Name defaults to icebath and Version to this build's version
	Name, Kind, Version string
	// The client is the desktop of the server's computer, which counts only on a connection Local made
	DesktopLocal bool
	// Server request kinds the window answers, every core kind when empty
	HandledRequests []string
	// What the client does itself, such as action.<name> for a client action it performs
	ClientFeatures []string
	// The window answers server requests such as approvals and questions. Only such a window declares handled kinds, and any other
	// window declares its label, desktop_local and client features alone
	Answers bool
}

// Hello declares the window of conn to its server and returns the server's whole answer: the declaration it recorded with the features
// and negotiated request kinds, its capabilities and health, and the parts its contributors gave. It fills the label, server requests,
// desktop_local, handled kinds and client features of request.Declare from info. The caller's watermarks, epochs and profiles, and any
// device the caller declared, stay as they are, and a nil request asks with no cursors. A label the server cannot take is declared as
// the nearest label it takes, and a capability it cannot take is left out alone, so one malformed entry never costs the window its
// approvals and prompts. When the server still refuses the declaration as invalid, Hello asks once more without the label. Each ask is
// bounded by 5 seconds.
func Hello(ctx context.Context, conn *connect.Client, info Info, request *serverv1.HelloRequest) (*serverv1.HelloResponse, error) {
	if request == nil {
		request = &serverv1.HelloRequest{}
	}
	if request.Declare == nil {
		request.Declare = &serverv1.DeclareRequest{}
	}
	declare := request.Declare
	declare.Client = clientLabel(info)
	declare.ServerRequests, declare.DesktopLocal, declare.HandledRequests, declare.ClientFeatures = nil, nil, nil, nil
	if info.DesktopLocal {
		// Being the desktop app on the server's computer is a fact about the client, which it declares whether or not it answers server
		// requests. The server takes it only over a local connection with an interactive ticket.
		declare.DesktopLocal = proto.Bool(true)
	}
	if info.Answers {
		info = windowInfo(info)
		declare.ServerRequests = proto.Bool(true)
		if len(info.HandledRequests) > 0 {
			// A window that names the kinds it handles is held to them, also when the server takes none of them: it handles none.
			if kinds := capabilities("handled_requests", info.HandledRequests); len(kinds) > 0 {
				declare.HandledRequests = kinds
			} else {
				declare.ServerRequests = proto.Bool(false)
			}
		}
	}
	// What the client does itself, such as opening a link, is a fact about the client, which it declares whether or not it answers
	// server requests.
	declare.ClientFeatures = capabilities("client_features", info.ClientFeatures)
	say := func() (*serverv1.HelloResponse, error) {
		asked, cancel := context.WithTimeout(ctx, helloWait)
		defer cancel()
		return serverv1connect.NewServerServiceClient(conn).Hello(asked, request)
	}
	answered, err := say()
	if connect.CodeOf(err) == connect.CodeInvalidArgument && declare.Client != nil {
		// The declaration is sent again without the label, so the window still receives approvals and prompts with every capability it
		// declared.
		log.Warn().Err(err).Str("name", declare.GetClient().GetName()).
			Msg("Server rejected client label, retrying declaration without label")
		declare.Client = nil
		answered, err = say()
	}
	return answered, err
}

// windowInfo returns info with the doctor and status kinds of an explicit handled list moved first, keeping the order of the rest, so a
// list cut to the most entries the server takes still holds the asks the client answers with its own checks and report sections.
func windowInfo(info Info) Info {
	if len(info.HandledRequests) == 0 {
		return info
	}
	own := func(kind string) bool {
		kind = strings.ToLower(strings.TrimSpace(kind))
		return kind == server.RequestDoctor || kind == server.RequestStatus
	}
	var first, rest []string
	for _, kind := range info.HandledRequests {
		if own(kind) {
			first = append(first, kind)
		} else {
			rest = append(rest, kind)
		}
	}
	info.HandledRequests = slices.Concat(first, rest)
	return info
}

// capabilities returns the entries of items the server takes as capability identifiers, trimmed and lowercased, in order, without
// blanks or duplicates, and at most server.CapabilitiesMost of them. Each entry left out is logged, so a malformed entry costs the
// window that entry and never its whole declaration, which would cost the window every prompt and approval.
func capabilities(field string, items []string) []string {
	var out []string
	for _, item := range items {
		key := strings.ToLower(strings.TrimSpace(item))
		if key == "" || slices.Contains(out, key) {
			continue
		}
		if problem := server.CapabilityProblem(key); problem != "" {
			log.Warn().Str("field", field).Str("entry", item).Str("problem", problem).
				Msg("Client capability is not one the server takes, declaring the others without it")
			continue
		}
		if len(out) == server.CapabilitiesMost {
			log.Warn().Str("field", field).Int("most", server.CapabilitiesMost).
				Msg("Client declares more capabilities than the server takes, declaring the first ones")
			break
		}
		out = append(out, key)
	}
	return out
}

// clientLabel builds the label of info's declaration: Name defaults to icebath, Version to this build's version or unknown, and Kind
// is the one info gives. A label the server would refuse is replaced by the nearest one it takes, and the change is logged.
func clientLabel(info Info) *serverv1.Client {
	label := server.Client{
		Name:    cmp.Or(info.Name, "icebath"),
		Kind:    info.Kind,
		Version: cmp.Or(info.Version, install.Running().Version, "unknown"),
	}
	if problem := server.ClientProblem(label); problem != "" {
		fitted := label.Fit()
		log.Warn().Str("problem", problem).Str("name", label.Name).Str("kind", label.Kind).Str("version", label.Version).
			Str("declared_name", fitted.Name).Str("declared_kind", fitted.Kind).Str("declared_version", fitted.Version).
			Msg("Client label is invalid, declaring sanitized label instead")
		label = fitted
	}
	return &serverv1.Client{Name: label.Name, Kind: label.Kind, Version: label.Version}
}
