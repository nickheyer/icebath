package server

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/peers"
	"github.com/nickheyer/icebath/v2/internal/server"
	peersv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
)

type service struct {
	config *config.Config
	verbs  *Verbs
}

// Register mounts the PeersService RPC handler and returns a Verbs instance for slash commands.
func Register(host *server.Server, cfg *config.Config, pe *peers.Peers) *Verbs {
	verbs := &Verbs{config: cfg, peers: pe}
	host.Register(&service{config: cfg, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	peersv1connect.RegisterPeersServiceHandler(services, s)
}

// Guards keeps saving a peer to the user: it saves the key of another icebath server and the address that key is sent to, so a changed
// address sends the saved key there, as BitwardenService.Setup and McpService.SaveKey are kept. /peers add and set run through Command
// are held in the verbs themselves.
func (s *service) Guards() map[string]string {
	return map[string]string{
		peersv1connect.PeersServiceSaveProcedure: server.CanLower,
	}
}

// failed maps peer errors to Connect RPC status codes.
func failed(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, peers.ErrNoPeer) {
		return connect.NewError(connect.CodeNotFound, err.Error())
	}
	if failure, ok := errors.AsType[*peers.Failure](err); ok {
		switch {
		case failure.Status == http.StatusUnauthorized || failure.Status == http.StatusForbidden:
			return connect.NewError(connect.CodePermissionDenied, err.Error())
		case failure.Status == http.StatusNotFound:
			return connect.NewError(connect.CodeNotFound, err.Error())
		case failure.Timeout:
			return connect.NewError(connect.CodeDeadlineExceeded, err.Error())
		}
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	if _, ok := errors.AsType[*connect.Error](err); ok {
		return err
	}
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

// told converts a Peer to its protobuf representation.
func (s *service) told(cfg *config.Config, peer peers.Peer) *peersv1.Peer {
	return &peersv1.Peer{Name: peer.Name, Url: peer.URL, Profile: peer.Profile, Note: peer.Note, Keyed: peer.Keyed,
		Variable: peers.KeyVariable(peer.Name), Needs: s.verbs.peers.Needs(cfg, peer.Name)}
}

func (s *service) List(ctx context.Context, request *peersv1.ListRequest) (*peersv1.ListResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	listed, reached, err := s.verbs.List(cfg)
	if err != nil {
		return nil, failed(err)
	}
	response := &peersv1.ListResponse{ReachedAt: reached}
	for _, peer := range listed {
		response.Peers = append(response.Peers, s.told(cfg, peer))
	}
	return response, nil
}

func (s *service) Save(ctx context.Context, request *peersv1.SaveRequest) (*peersv1.SaveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	given := request.GetPeer()
	saved, added, err := s.verbs.peers.Save(cfg, peers.Peer{Name: given.GetName(), URL: given.GetUrl(), Profile: given.GetProfile(),
		Note: given.GetNote()}, request.GetKey())
	if err != nil {
		return nil, failed(err)
	}
	return &peersv1.SaveResponse{Peer: s.told(cfg, saved), Added: added}, nil
}

func (s *service) Remove(ctx context.Context, request *peersv1.RemoveRequest) (*peersv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.verbs.peers.Remove(cfg, request.GetName()); err != nil {
		return nil, failed(err)
	}
	return &peersv1.RemoveResponse{}, nil
}

func (s *service) Check(ctx context.Context, request *peersv1.CheckRequest) (*peersv1.CheckResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	health, err := s.verbs.peers.Check(ctx, cfg, request.GetTarget())
	if err != nil {
		return nil, failed(err)
	}
	return &peersv1.CheckResponse{Reached: health.Reached, Keyed: health.Keyed, Version: health.Version, Profile: health.Profile,
		Serves: health.Serves, Lacks: health.Lacks, Took: health.Took.Milliseconds(), Problem: health.Problem}, nil
}

func (s *service) Run(ctx context.Context, request *peersv1.RunRequest) (*peersv1.RunResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	started, err := s.verbs.peers.Run(ctx, cfg, request.GetTarget(), request.GetText(), request.GetKey(), request.GetSession())
	if err != nil {
		return nil, failed(err)
	}
	return &peersv1.RunResponse{Run: started.Run, Status: started.Status, Session: started.Session, Key: started.Key,
		Replayed: started.Replayed, Durable: started.Durable}, nil
}

// standing converts a peer run status to its protobuf representation.
func standing(of peers.Standing) *peersv1.Standing {
	return &peersv1.Standing{Run: of.Run, Status: of.Status, Session: of.Session, Output: of.Output, Error: of.Error,
		Waiting: int32(of.Waiting)}
}

func (s *service) Status(ctx context.Context, request *peersv1.StatusRequest) (*peersv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	stood, err := s.verbs.peers.Status(ctx, cfg, request.GetTarget(), request.GetRun())
	if err != nil {
		return nil, failed(err)
	}
	return &peersv1.StatusResponse{Standing: standing(stood)}, nil
}

func (s *service) Stop(ctx context.Context, request *peersv1.StopRequest) (*peersv1.StopResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	stood, err := s.verbs.peers.Stop(ctx, cfg, request.GetTarget(), request.GetRun())
	if err != nil {
		return nil, failed(err)
	}
	return &peersv1.StopResponse{Standing: standing(stood)}, nil
}

func (s *service) Command(ctx context.Context, request *peersv1.CommandRequest) (*peersv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, ok, err := s.verbs.Run(ctx, From{Config: cfg}, request.GetWords())
	if refusal, refused := errors.AsType[*connect.Error](err); refused {
		// A refusal of the caller's standing (server.Demand) says its words without its code.
		return &peersv1.CommandResponse{Ok: ok, Output: refusal.Message()}, nil
	}
	if err != nil {
		return &peersv1.CommandResponse{Ok: ok, Output: err.Error()}, nil
	}
	return &peersv1.CommandResponse{Ok: ok, Output: said}, nil
}
