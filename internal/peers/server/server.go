package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/peers"
	"github.com/lotekrelay/icebath/v2/internal/server"
	peersv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/peers/v1/peersv1connect"
)

type service struct {
	config *config.Config
	verbs  *Verbs

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	saved    server.Receipts[*peersv1.SaveResponse]
	removed  server.Receipts[*peersv1.RemoveResponse]
	ran      server.Receipts[*peersv1.RunResponse]
	stopped  server.Receipts[*peersv1.StopResponse]
	forgot   server.Receipts[*peersv1.ForgetResponse]
	commands server.Receipts[*peersv1.CommandResponse]
}

// scoped joins the profile a request acts for and the objects it names into the scope its request ID is kept under.
func scoped(profile string, named ...string) string {
	return strings.Join(append([]string{profile}, named...), "\x00")
}

// lasting returns the context the work of a request runs under: one the caller's leaving does not end when the request carries a
// request ID, so the first request finishes what it started and its repeat gets the answer.
func lasting(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// runKey returns the idempotency key a run started with the request ID id sends the peer, so a request sent again after this server
// restarted, when its answer is no longer kept here, starts no second run on a peer that keeps its keys.
func runKey(profile, target, id string) string {
	sum := sha256.Sum256([]byte(scoped(profile, target, id)))
	return "request-" + hex.EncodeToString(sum[:16])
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
	return s.saved.Once(ctx, scoped(cfg.Profile(), given.GetName()), request.GetRequestId(), func() (*peersv1.SaveResponse, error) {
		saved, added, err := s.verbs.peers.Save(cfg, peers.Peer{Name: given.GetName(), URL: given.GetUrl(), Profile: given.GetProfile(),
			Note: given.GetNote()}, request.GetKey())
		if err != nil {
			return nil, failed(err)
		}
		return &peersv1.SaveResponse{Peer: s.told(cfg, saved), Added: added}, nil
	})
}

func (s *service) Remove(ctx context.Context, request *peersv1.RemoveRequest) (*peersv1.RemoveResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.removed.Once(ctx, scoped(cfg.Profile(), request.GetName()), request.GetRequestId(), func() (*peersv1.RemoveResponse, error) {
		if err := s.verbs.peers.Remove(cfg, request.GetName()); err != nil {
			return nil, failed(err)
		}
		return &peersv1.RemoveResponse{}, nil
	})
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
	id := request.GetRequestId()
	return s.ran.Once(ctx, scoped(cfg.Profile(), request.GetTarget()), id, func() (*peersv1.RunResponse, error) {
		key := request.GetKey()
		if key == "" && id != "" {
			key = runKey(cfg.Profile(), request.GetTarget(), id)
		}
		started, err := s.verbs.peers.Run(lasting(ctx, id), cfg, request.GetTarget(), request.GetText(), key, request.GetSession())
		if err != nil {
			return nil, failed(err)
		}
		return &peersv1.RunResponse{Run: started.Run, Status: started.Status, Session: started.Session, Key: started.Key,
			Replayed: started.Replayed, Durable: started.Durable}, nil
	})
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
	key := request.GetRequestId()
	return s.stopped.Once(ctx, scoped(cfg.Profile(), request.GetTarget(), request.GetRun()), key, func() (*peersv1.StopResponse, error) {
		stood, err := s.verbs.peers.Stop(lasting(ctx, key), cfg, request.GetTarget(), request.GetRun())
		if err != nil {
			return nil, failed(err)
		}
		return &peersv1.StopResponse{Standing: standing(stood)}, nil
	})
}

// startedRun converts a run the profile keeps to its protobuf representation.
func (s *service) startedRun(profile string, run peers.Kept) *peersv1.StartedRun {
	out := &peersv1.StartedRun{Target: run.Target, Text: run.Text, Standing: standing(run.Standing), Run: run.Run, Session: run.Session,
		Key: run.Key, Problem: run.Problem, Finished: run.Finished(), Followed: s.verbs.peers.Followed(profile, run.Target, run.Run)}
	if !run.Started.IsZero() {
		out.Started = timestamppb.New(run.Started)
	}
	if !run.Read.IsZero() {
		out.Read = timestamppb.New(run.Read)
	}
	return out
}

func (s *service) Runs(ctx context.Context, request *peersv1.RunsRequest) (*peersv1.RunsResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	runs, err := s.verbs.peers.Runs(cfg, request.GetTarget())
	if err != nil {
		return nil, failed(err)
	}
	response := &peersv1.RunsResponse{}
	for _, run := range runs {
		response.Runs = append(response.Runs, s.startedRun(cfg.Profile(), run))
	}
	return response, nil
}

// Watch sends every run Runs lists, then listed, then each run that started or changed and each run the profile no longer keeps, as
// the kept runs change, until the client disconnects.
func (s *service) Watch(ctx context.Context, request *peersv1.WatchRunsRequest, out peersv1connect.PeersServiceWatchServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	wake := make(chan struct{}, 1)
	defer s.verbs.peers.Listen(func(profile string) {
		if profile != cfg.Profile() {
			return
		}
		select {
		case wake <- struct{}{}:
		default:
		}
	})()
	sent := map[string]*peersv1.StartedRun{}
	listed := false
	for {
		runs, err := s.verbs.peers.Runs(cfg, request.GetTarget())
		if err != nil {
			return failed(err)
		}
		held := map[string]bool{}
		for _, run := range runs {
			key := run.Target + "\x00" + run.Run
			held[key] = true
			told := s.startedRun(cfg.Profile(), run)
			if before, ok := sent[key]; ok && proto.Equal(before, told) {
				continue
			}
			if err := out.Send(&peersv1.WatchRunsResponse{Event: &peersv1.WatchRunsResponse_Run{Run: told}}); err != nil {
				return err
			}
			sent[key] = told
		}
		for key, before := range sent {
			if held[key] {
				continue
			}
			if err := out.Send(&peersv1.WatchRunsResponse{Event: &peersv1.WatchRunsResponse_Forgotten{Forgotten: before}}); err != nil {
				return err
			}
			delete(sent, key)
		}
		if !listed {
			if err := out.Send(&peersv1.WatchRunsResponse{Event: &peersv1.WatchRunsResponse_Listed{Listed: true}}); err != nil {
				return err
			}
			listed = true
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		}
	}
}

func (s *service) Forget(ctx context.Context, request *peersv1.ForgetRequest) (*peersv1.ForgetResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := scoped(cfg.Profile(), request.GetTarget(), request.GetRun())
	return s.forgot.Once(ctx, scope, request.GetRequestId(), func() (*peersv1.ForgetResponse, error) {
		forgot, err := s.verbs.peers.Forget(cfg, request.GetTarget(), request.GetRun())
		if err != nil {
			return nil, failed(err)
		}
		return &peersv1.ForgetResponse{Forgot: forgot}, nil
	})
}

func (s *service) Command(ctx context.Context, request *peersv1.CommandRequest) (*peersv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.commands.Once(ctx, cfg.Profile(), key, func() (*peersv1.CommandResponse, error) {
		said, ok, err := s.verbs.Run(lasting(ctx, key), From{Config: cfg}, request.GetWords())
		if refusal, refused := errors.AsType[*connect.Error](err); refused {
			// A refusal of the caller's standing (server.Demand) says its words without its code.
			return &peersv1.CommandResponse{Ok: ok, Output: refusal.Message()}, nil
		}
		if err != nil {
			return &peersv1.CommandResponse{Ok: ok, Output: err.Error()}, nil
		}
		return &peersv1.CommandResponse{Ok: ok, Output: said}, nil
	})
}
