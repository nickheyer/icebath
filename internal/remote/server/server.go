package server

import (
	"context"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/remote"
	"github.com/lotekrelay/icebath/v2/internal/server"
	remotev1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/remote/v1/remotev1connect"
)

type service struct {
	verbs *Verbs
}

// Register mounts RemoteService on host and returns the verbs /server runs.
func Register(host *server.Server, cfg *config.Config, rm *remote.Remote) *Verbs {
	verbs := &Verbs{config: cfg, remote: rm, server: host}
	host.Register(&service{verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	remotev1connect.RegisterRemoteServiceHandler(services, s)
}

// Reads opens to an agent process the procedures that only read the saved server, which an agent process gets without credentials.
func (s *service) Reads() []string {
	return []string{remotev1connect.RemoteServiceGetProcedure, remotev1connect.RemoteServiceWatchProcedure}
}

// told converts a saved server, in the form the caller may see, to its message.
func told(saved Saved) *remotev1.GetResponse {
	return &remotev1.GetResponse{Profile: saved.Profile, Address: saved.Address, Shown: saved.Shown, HasPassword: saved.Password,
		Cleartext: saved.Cleartext, Problem: saved.Problem}
}

func (s *service) Get(ctx context.Context, request *remotev1.GetRequest) (*remotev1.GetResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return told(s.verbs.Saved(ctx, cfg)), nil
}

// Watch sends what Get answers at once, then again each time the saved server of the profile changes, until the caller goes away.
func (s *service) Watch(ctx context.Context, request *remotev1.GetRequest, stream remotev1connect.RemoteServiceWatchServerStream) error {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	watch, stop := context.WithCancel(ctx)
	defer stop()
	var failed error
	s.verbs.Follow(watch, cfg, func(saved Saved) {
		if failed = stream.Send(told(saved)); failed != nil {
			stop()
		}
	})
	if ctx.Err() != nil {
		return nil
	}
	return failed
}

// Set saves the server of the profile, held to server.CanLower, or clears it, which needs no more than the profile.
func (s *service) Set(ctx context.Context, request *remotev1.SetRequest) (*remotev1.SetResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetClear() {
		note, err := s.verbs.Clear(cfg)
		if err != nil {
			return nil, err
		}
		return &remotev1.SetResponse{Note: note}, nil
	}
	shown, note, err := s.verbs.Set(ctx, cfg, request.GetAddress(), request.GetPassword(), "Saving the server of profile "+cfg.Profile())
	if err != nil {
		return nil, err
	}
	return &remotev1.SetResponse{Address: shown, Note: note}, nil
}

func (s *service) Check(ctx context.Context, request *remotev1.CheckRequest) (*remotev1.CheckResponse, error) {
	cfg, err := s.verbs.Profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	checked, err := s.verbs.Check(ctx, cfg, request.GetAddress(), request.GetPassword())
	if err != nil {
		return nil, err
	}
	return &remotev1.CheckResponse{Answers: checked.Answers, Rejected: checked.Rejected, Problem: checked.Problem,
		Address: checked.Shown}, nil
}
