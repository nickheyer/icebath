package server

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/slash"
	spotifyv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/spotify/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/spotify/v1/spotifyv1connect"
)

type service struct {
	config   *config.Config
	accounts *account.Accounts
	verbs    *Verbs
	// The answers of the requests that carried a request ID, one set per RPC, so a request sent again gets the first answer
	controlled server.Receipts[*spotifyv1.ControlResponse]
	pasted     server.Receipts[*spotifyv1.PasteResponse]
	commanded  server.Receipts[*spotifyv1.CommandResponse]
}

// Registers the Spotify Connect service and returns the /spotify verb runner
func Register(registry *server.Registry, cfg *config.Config, accounts *account.Accounts) *Verbs {
	verbs := &Verbs{config: cfg, accounts: accounts}
	registry.Register(&service{config: cfg, accounts: accounts, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	spotifyv1connect.RegisterSpotifyServiceHandler(services, s)
}

// Guards keeps signing in to Spotify to the user: starting a sign-in and handing it the pasted address save the account's tokens for the
// agent's Spotify tool, as ProviderService.StartSignIn and AnswerSignIn are kept. Cancelling and signing out only take away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		spotifyv1connect.SpotifyServiceSignInProcedure: server.CanLower,
		spotifyv1connect.SpotifyServicePasteProcedure:  server.CanLower,
	}
}

func (s *service) Status(ctx context.Context, request *spotifyv1.StatusRequest) (*spotifyv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	signin, found, err := s.accounts.Kept(cfg)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	response := &spotifyv1.StatusResponse{Unready: account.Unready(cfg), ClientId: cfg.GetString(spotifyconfig.ClientID),
		Redirect: cfg.GetString(spotifyconfig.Redirect)}
	if running, ok := s.accounts.Signing(cfg.Profile(), ""); ok {
		response.Signing = running.ID
	}
	if !found {
		return response, nil
	}
	response.SignedIn = signin.Usable()
	response.User, response.Name, response.Scopes, response.Missing = signin.User, signin.Name, signin.Scopes(), account.Missing(signin)
	response.Renews, response.Refused = signin.Refresh != "" && signin.Refused == "", signin.Refused
	if !signin.Expires.IsZero() {
		response.Expires = timestamppb.New(signin.Expires)
	}
	return response, nil
}

// Converts an account device to its protobuf representation
func device(d account.Device) *spotifyv1.Device {
	volume := int32(-1)
	if d.Volume != nil {
		volume = int32(*d.Volume)
	}
	return &spotifyv1.Device{Id: d.ID, Name: d.Name, Type: d.Type, Active: d.Active, Restricted: d.Restricted, Private: d.Private, Volume: volume}
}

// Maps account errors to Connect status codes
func refused(err error) error {
	if failure, ok := errors.AsType[*account.Failure](err); ok {
		switch failure.Outcome {
		case account.Limited:
			return server.Refuse(connect.CodeResourceExhausted, err)
		case account.SignedOut:
			return server.Refuse(connect.CodeUnauthenticated, err)
		case account.Unreached:
			return server.Refuse(connect.CodeUnavailable, err)
		}
		return server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return server.Refuse(connect.CodeFailedPrecondition, err)
}

func (s *service) Player(ctx context.Context, request *spotifyv1.PlayerRequest) (*spotifyv1.PlayerResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	player, err := s.accounts.Player(ctx, cfg)
	if err != nil {
		return nil, refused(err)
	}
	response := &spotifyv1.PlayerResponse{Active: player.Active, Playing: player.Playing, ProgressMs: int64(player.Progress), Shuffle: player.Shuffle,
		Repeat: player.Repeat}
	if player.Active {
		response.Device = device(player.Device)
	}
	if player.Context != nil {
		response.Context = player.Context.URI
	}
	if item := player.Item; item != nil {
		response.Item = &spotifyv1.Item{Kind: item.Kind, Name: item.Name, By: item.By(), Uri: item.URI, DurationMs: int64(item.Duration)}
		if item.Album != nil {
			response.Item.Album = item.Album.Name
		}
	}
	return response, nil
}

func (s *service) Devices(ctx context.Context, request *spotifyv1.DevicesRequest) (*spotifyv1.DevicesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	devices, err := s.accounts.Devices(ctx, cfg)
	if err != nil {
		return nil, refused(err)
	}
	response := &spotifyv1.DevicesResponse{}
	for _, d := range devices {
		response.Devices = append(response.Devices, device(d))
	}
	return response, nil
}

// Supported playback control verbs for the Control RPC
var controls = []string{"play", "pause", "toggle", "next", "previous", "volume", "shuffle", "repeat", "seek", "transfer"}

func (s *service) Control(ctx context.Context, request *spotifyv1.ControlRequest) (*spotifyv1.ControlResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !slices.Contains(controls, request.GetVerb()) {
		return nil, server.Refuse(connect.CodeInvalidArgument, errors.New("Unsupported Spotify control: "+request.GetVerb()+"."))
	}
	return s.controlled.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*spotifyv1.ControlResponse, error) {
		// The action goes on when its caller goes away, so the same request sent again reads its answer instead of acting twice.
		said, err := s.verbs.Control(context.WithoutCancel(ctx), cfg, request.GetVerb(), request.GetValue(), request.GetDevice())
		if err != nil {
			return nil, refused(err)
		}
		return &spotifyv1.ControlResponse{Said: said}, nil
	})
}

// Streams OAuth sign-in progress and completion events, canceling if the client disconnects
func (s *service) SignIn(ctx context.Context, request *spotifyv1.SignInRequest, stream spotifyv1connect.SpotifyServiceSignInServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	signing, err := s.accounts.SignIn(cfg)
	if err != nil {
		return stream.Send(&spotifyv1.SignInEvent{Done: true, Error: account.Said(err)})
	}
	if err := stream.Send(&spotifyv1.SignInEvent{Id: signing.ID, Link: signing.Link, Redirect: signing.Redirect}); err != nil {
		signing.Cancel()
		return err
	}
	select {
	case <-signing.Done():
	case <-ctx.Done():
		signing.Cancel()
		<-signing.Done()
	}
	signin, err := signing.Result()
	event := &spotifyv1.SignInEvent{Id: signing.ID, Done: true, Name: signin.Who()}
	if err != nil {
		event.Error = account.Said(err)
	}
	return stream.Send(event)
}

func (s *service) Paste(ctx context.Context, request *spotifyv1.PasteRequest) (*spotifyv1.PasteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.pasted.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*spotifyv1.PasteResponse, error) {
		signing, ok := s.accounts.Signing(cfg.Profile(), request.GetId())
		if !ok {
			return nil, server.Refuse(connect.CodeNotFound, errors.New("That Spotify sign-in session is no longer active. Start a new one."))
		}
		if err := signing.Deliver(request.GetPasted()); err != nil {
			return nil, server.Refuse(connect.CodeInvalidArgument, err)
		}
		return &spotifyv1.PasteResponse{}, nil
	})
}

func (s *service) CancelSignIn(ctx context.Context, request *spotifyv1.CancelSignInRequest) (*spotifyv1.CancelSignInResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if signing, ok := s.accounts.Signing(cfg.Profile(), request.GetId()); ok {
		signing.Cancel()
	}
	return &spotifyv1.CancelSignInResponse{}, nil
}

func (s *service) SignOut(ctx context.Context, request *spotifyv1.SignOutRequest) (*spotifyv1.SignOutResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	removed, err := s.accounts.SignOut(ctx, cfg)
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &spotifyv1.SignOutResponse{Removed: removed}, nil
}

// Runs a /spotify command for the requested profile without chat permission limits
func (s *service) Command(ctx context.Context, request *spotifyv1.CommandRequest) (*spotifyv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.commanded.Once(ctx, cfg.Profile(), request.GetRequestId(), func() (*spotifyv1.CommandResponse, error) {
		// The command goes on when its caller goes away, so the same request sent again reads its answer instead of running twice.
		said, err := slash.Answered(s.verbs.Run(context.WithoutCancel(ctx), From{Profile: cfg.Profile()}, request.GetLine()))
		if _, refused := errors.AsType[*connect.Error](err); refused {
			// A refusal of the caller's standing (server.Demand) keeps its own code and words.
			return nil, err
		}
		if err != nil {
			return nil, server.Refuse(connect.CodeFailedPrecondition, err)
		}
		return &spotifyv1.CommandResponse{Said: said}, nil
	})
}
