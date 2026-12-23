package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/anypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
	serverconfig "github.com/lotekrelay/icebath/v2/internal/server/config"
	serverv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/server/v1/serverv1connect"
)

type service struct {
	server *server.Server
}

// Register mounts the Connect ServerService on host: health, liveness, capability negotiation, hello, presence, viewers, running
// work, hosting, and the link another computer connects with.
func Register(host *server.Server) {
	host.Register(&service{server: host})
}

func (s *service) Mount(services *connect.Server) {
	serverv1connect.RegisterServerServiceHandler(services, s)
}

// Reads opens to an agent process the procedures that only report how the server is doing.
func (s *service) Reads() []string {
	return []string{serverv1connect.ServerServiceHealthProcedure, serverv1connect.ServerServicePingProcedure,
		serverv1connect.ServerServiceCapabilitiesProcedure, serverv1connect.ServerServiceViewersProcedure,
		serverv1connect.ServerServiceBusyProcedure}
}

func (s *service) Health(ctx context.Context, _ *serverv1.HealthRequest) (*serverv1.HealthResponse, error) {
	return s.health(ctx), nil
}

// health converts the server's health to its message.
func (s *service) health(ctx context.Context) *serverv1.HealthResponse {
	health := s.server.Health(ctx)
	response := &serverv1.HealthResponse{Well: health.Well(), Address: health.At, Inside: health.Inside}
	if !health.Since.IsZero() {
		response.Since = timestamppb.New(health.Since)
	}
	for _, problem := range health.Problems {
		response.Problems = append(response.Problems, &serverv1.Problem{Name: problem.Name, Title: problem.Title, Why: problem.Why})
	}
	return response
}

func (s *service) Ping(context.Context, *serverv1.PingRequest) (*serverv1.PingResponse, error) {
	return &serverv1.PingResponse{Pong: true}, nil
}

func (s *service) Capabilities(ctx context.Context, _ *serverv1.CapabilitiesRequest) (*serverv1.CapabilitiesResponse, error) {
	return capabilities(s.server.Capabilities(ctx)), nil
}

// capabilities converts what the server offers to its message.
func capabilities(offered server.Declared) *serverv1.CapabilitiesResponse {
	return &serverv1.CapabilitiesResponse{Features: offered.Features, ResumedHandshake: true, Requests: offered.Requests,
		ClientActivity: offered.ClientActivity}
}

func (s *service) Declare(ctx context.Context, request *serverv1.DeclareRequest) (*serverv1.DeclareResponse, error) {
	declared, err := s.server.Declare(ctx, declaration(request))
	if err != nil {
		return nil, refused(err)
	}
	return answer(declared), nil
}

// declaration converts a declare request to the server's declaration.
func declaration(request *serverv1.DeclareRequest) server.Declaration {
	if request == nil {
		return server.Declaration{}
	}
	d := server.Declaration{
		ServerRequests:  request.ServerRequests,
		DesktopLocal:    request.DesktopLocal,
		HandledRequests: request.GetHandledRequests(),
		ClientFeatures:  request.GetClientFeatures(),
	}
	if c := request.GetClient(); c != nil {
		d.Client = &server.Client{Name: c.GetName(), Version: c.GetVersion(), Kind: c.GetKind()}
	}
	if device := request.GetDevice(); device != nil {
		d.Device = &server.Device{ID: device.GetDeviceId(), Mode: device.GetMode(), OS: device.GetOs(), OSVersion: device.GetOsVersion(),
			Arch: device.GetArch(), Hostname: device.GetHostname(), Username: device.GetUsername(), Home: device.GetHome(),
			Shell: device.GetShell(), ShellAvailable: device.GetShellAvailable(), Cwd: device.GetCwd(), TempDir: device.GetTempDir(),
			ComputerUse: device.GetComputerUse(), AppVersion: device.GetAppVersion()}
	}
	return d
}

// answer converts a declaration's answer to its message.
func answer(declared server.Declared) *serverv1.DeclareResponse {
	return &serverv1.DeclareResponse{
		Requests:           declared.Requests,
		Features:           declared.Features,
		ClientActivity:     declared.ClientActivity,
		DesktopLocal:       declared.DesktopLocal,
		NegotiatedRequests: declared.NegotiatedRequests,
	}
}

// refused maps a malformed declaration to an invalid-argument error.
func refused(err error) error {
	if declaration, ok := errors.AsType[*server.RefusedDeclaration](err); ok {
		return server.Refuse(connect.CodeInvalidArgument, declaration)
	}
	return err
}

func (s *service) Hello(ctx context.Context, request *serverv1.HelloRequest) (*serverv1.HelloResponse, error) {
	declare := request.GetDeclare()
	if declare == nil {
		declare = &serverv1.DeclareRequest{}
	}
	said, err := s.server.SayHello(ctx, declaration(declare), server.Hello{Watermarks: request.GetWatermarks(), Epochs: request.GetEpochs(),
		Profiles: request.GetProfiles()})
	if err != nil {
		return nil, refused(err)
	}
	response := &serverv1.HelloResponse{Declared: answer(said.Declared), Capabilities: capabilities(said.Declared), Health: s.health(ctx)}
	for _, part := range said.Parts {
		packed, err := anypb.New(part.Message)
		if err != nil {
			response.Refused = append(response.Refused, &serverv1.Refusal{Part: part.Part, Why: "The " + part.Part + " part could not be encoded."})
			continue
		}
		response.Parts = append(response.Parts, packed)
	}
	for _, refusal := range said.Refused {
		response.Refused = append(response.Refused, &serverv1.Refusal{Part: refusal.Part, Why: refusal.Why})
	}
	return response, nil
}

func (s *service) Activity(ctx context.Context, request *serverv1.ActivityRequest) (*serverv1.ActivityResponse, error) {
	err := s.server.Report(ctx, server.Activity{Sessions: request.GetSessions(), Idle: request.GetIdleSeconds(), Basis: request.GetBasis(),
		CanAlert: request.CanAlert, Away: request.GetAway()})
	if err != nil {
		return nil, err
	}
	return &serverv1.ActivityResponse{}, nil
}

func (s *service) Viewers(ctx context.Context, request *serverv1.ViewersRequest) (*serverv1.ViewersResponse, error) {
	if request.GetSessionId() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Name the session whose viewers to list.")
	}
	cfg, err := server.Profile(ctx, s.server.Config(), request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &serverv1.ViewersResponse{}
	for _, viewer := range s.server.Windows.Viewers(cfg.Profile(), request.GetSessionId()) {
		entry := &serverv1.Viewer{Name: viewer.Name, Kind: viewer.Kind, Basis: viewer.Basis, CanAlert: viewer.CanAlert}
		if viewer.Basis != "" {
			idle := viewer.Idle
			entry.IdleSeconds = &idle
		}
		response.Viewers = append(response.Viewers, entry)
	}
	return response, nil
}

// Busy reports the running work the caller may see on this server, which a client checks before it leaves for another server.
func (s *service) Busy(ctx context.Context, _ *serverv1.BusyRequest) (*serverv1.BusyResponse, error) {
	work := s.server.Busy(ctx)
	return &serverv1.BusyResponse{
		WorkingSessions:  int32(work.Working),
		WaitingSessions:  int32(work.Waiting),
		RunningSubagents: int32(work.Subagents),
		ProfileBusy:      work.Held,
		Summary:          work.Summary(false, ""),
	}, nil
}

// Link builds the link a client on another computer connects to this server with (Linked). The link carries the server password, which
// reaches every profile, so a connection held to one profile is refused. An agent process never gets here: the procedure is not among
// the Reads.
func (s *service) Link(ctx context.Context, _ *serverv1.LinkRequest) (*serverv1.LinkResponse, error) {
	if _, scoped := server.Scoped(ctx); scoped {
		return nil, connect.NewError(connect.CodePermissionDenied, remote.Withheld)
	}
	linked := Linked(s.server)
	return &serverv1.LinkResponse{Url: linked.URL, Address: linked.Address, HasPassword: linked.Password != "",
		Problem: linked.Problem, Password: linked.Password}, nil
}

// Linked builds the link a client on another computer connects to srv with: from server.public_url or else the address srv listens on,
// with the password that listener accepts, which a changed password setting replaces only once the server starts again.
func Linked(srv *server.Server) remote.Linked {
	cfg := srv.Config()
	listen, _ := srv.Serving()
	return remote.Link(cfg.GetString(serverconfig.PublicURL), listen, cfg.GetString(serverconfig.Address), srv.Password())
}

// Hosting streams the process that hosts the settings folder this connection reaches, then a last event once it stops hosting it. The
// stream stays open after that last event until the client closes it, so an embedded server that stops hosting waits for the clients
// attached to it to move on before it closes its listener.
func (s *service) Hosting(ctx context.Context, _ *serverv1.HostingRequest, stream serverv1connect.ServerServiceHostingServerStream) error {
	tenure := s.server.Tenure()
	if tenure == nil {
		return connect.NewError(connect.CodeFailedPrecondition, "This process does not host its settings folder for the other clients "+
			"of this computer.")
	}
	defer tenure.Follow()()
	event := &serverv1.HostingEvent{Embedded: tenure.Embedded, Pid: int64(tenure.PID)}
	if err := stream.Send(event); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return nil
	case <-tenure.Gone():
	}
	event.Leaving, event.Replaced = true, tenure.Replaced()
	if err := stream.Send(event); err != nil {
		return err
	}
	<-ctx.Done()
	return nil
}
