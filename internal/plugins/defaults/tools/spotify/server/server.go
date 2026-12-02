package server

import (
	"context"
	"errors"
	"slices"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/account"
	spotifyconfig "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/spotify/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/slash"
	spotifyv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/spotify/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/spotify/v1/spotifyv1connect"
)

type service struct {
	config   *config.Config
	accounts *account.Accounts
	verbs    *Verbs
}

// Mounts the Spotify service and gives the words of /spotify, which the slash commands run too
func Register(registry *server.Registry, cfg *config.Config, accounts *account.Accounts) *Verbs {
	verbs := &Verbs{config: cfg, accounts: accounts}
	registry.Register(&service{config: cfg, accounts: accounts, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	spotifyv1connect.RegisterSpotifyServiceHandler(services, s)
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

// A device as the service tells of it
func device(d account.Device) *spotifyv1.Device {
	volume := int32(-1)
	if d.Volume != nil {
		volume = int32(*d.Volume)
	}
	return &spotifyv1.Device{Id: d.ID, Name: d.Name, Type: d.Type, Active: d.Active, Restricted: d.Restricted, Private: d.Private, Volume: volume}
}

// Failure of a call to Spotify as the service answers it: a profile not signed in as a failed precondition, a limit as resource exhausted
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

// Verbs a window may run through Control
var controls = []string{"play", "pause", "toggle", "next", "previous", "volume", "shuffle", "repeat", "seek", "transfer"}

func (s *service) Control(ctx context.Context, request *spotifyv1.ControlRequest) (*spotifyv1.ControlResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !slices.Contains(controls, request.GetVerb()) {
		return nil, server.Refuse(connect.CodeInvalidArgument, errors.New("Spotify has no control "+request.GetVerb()+"."))
	}
	said, err := s.verbs.Control(ctx, cfg, request.GetVerb(), request.GetValue(), request.GetDevice())
	if err != nil {
		return nil, refused(err)
	}
	return &spotifyv1.ControlResponse{Said: said}, nil
}

// Starts a sign-in and sends its link, then waits for it to end and sends how it ended; the window leaving stops it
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
	signing, ok := s.accounts.Signing(cfg.Profile(), request.GetId())
	if !ok {
		return nil, server.Refuse(connect.CodeNotFound, errors.New("That sign-in to Spotify is no longer running. Start it again."))
	}
	if err := signing.Deliver(request.GetPasted()); err != nil {
		return nil, server.Refuse(connect.CodeInvalidArgument, err)
	}
	return &spotifyv1.PasteResponse{}, nil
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

// Runs words of /spotify typed on the screen, by the person at the window, who may run every verb
func (s *service) Command(ctx context.Context, request *spotifyv1.CommandRequest) (*spotifyv1.CommandResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	said, err := slash.Answered(s.verbs.Run(ctx, From{Profile: cfg.Profile()}, request.GetLine()))
	if err != nil {
		return nil, server.Refuse(connect.CodeFailedPrecondition, err)
	}
	return &spotifyv1.CommandResponse{Said: said}, nil
}
