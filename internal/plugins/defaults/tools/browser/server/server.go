// Connect service of the browser tools, through which /browser and `icebath browser` reach the browsers of the machine the server runs on
package server

import (
	"context"
	"errors"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/config"
	browsertools "github.com/nickheyer/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/nickheyer/icebath/v2/internal/server"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

type service struct {
	config  *config.Config
	browser *browsertools.Browser
	host    *browser.Browser
}

func Register(registry *server.Registry, cfg *config.Config, b *browsertools.Browser, host *browser.Browser) {
	registry.Register(&service{config: cfg, browser: b, host: host})
}

func (s *service) Mount(services *connect.Server) {
	browserv1connect.RegisterBrowserServiceHandler(services, s)
}

func (s *service) Status(ctx context.Context, request *browserv1.StatusRequest) (*browserv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	// The address in the form the settings write it, never with the value of a variable it refers to. Masked hides each credential query
	// parameter, each long path token and the password in the user info, where a cloud browser may carry its key
	return &browserv1.StatusResponse{Connected: s.browser.Endpoint(cfg) != "", Url: browsertools.Masked(cfg, s.browser.Shown(cfg)),
		Variable: s.browser.Holder(cfg)}, nil
}

func (s *service) Connect(ctx context.Context, request *browserv1.ConnectRequest, out browserv1connect.BrowserServiceConnectServerStream) error {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	var sent error
	say := func(message, level string) {
		if sent == nil {
			sent = out.Send(&browserv1.ConnectEvent{Event: &browserv1.ConnectEvent_Progress{Progress: &browserv1.Progress{Message: message, Level: level}}})
		}
	}
	connected, endpoint, err := s.browser.Connect(ctx, cfg, request.GetUrl(), say)
	// Connect masks the address in each refusal and failure it words, and the address and the note below go through Masked, so a key in
	// the query, a path token or a password never reaches a client
	if bad, ok := errors.AsType[*browsertools.BadAddress](err); ok {
		return connect.NewError(connect.CodeInvalidArgument, bad.Error())
	}
	if err != nil {
		return connect.NewError(connect.CodeUnavailable, err.Error())
	}
	if sent != nil {
		return sent
	}
	shown := browsertools.Masked(cfg, endpoint)
	note := "Connected to your browser at " + shown + ". Every agent session browses there."
	if !connected {
		note = "Your browser is not connected yet. The steps above say why."
	}
	return out.Send(&browserv1.ConnectEvent{Event: &browserv1.ConnectEvent_Connected{Connected: &browserv1.Connected{Connected: connected,
		Url: shown, Note: note}}})
}

func (s *service) Disconnect(ctx context.Context, request *browserv1.DisconnectRequest) (*browserv1.DisconnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	note, held, err := s.browser.Disconnect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &browserv1.DisconnectResponse{Note: note, Held: held}, nil
}

func (s *service) CloseProfile(ctx context.Context, request *browserv1.CloseProfileRequest) (*browserv1.CloseProfileResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	closed, message := s.browser.CloseProfile(cfg, request.GetBrowser())
	return &browserv1.CloseProfileResponse{Closed: closed, Message: message}, nil
}

func (s *service) Services(ctx context.Context, request *browserv1.ServicesRequest) (*browserv1.ServicesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	response := &browserv1.ServicesResponse{}
	if chosen, picked := browser.Chosen(cfg); picked {
		response.Chosen = chosen
	}
	for _, place := range s.host.Places(ctx, cfg) {
		response.Services = append(response.Services, &browserv1.Service{Name: place.Name, Title: place.Title, About: place.About, State: place.State,
			Ready: place.Ready, Section: place.Section, Chosen: place.Chosen, Keys: place.Keys, Group: place.Group, Watch: place.Watch,
			Cost: place.Cost})
	}
	return response, nil
}

func (s *service) Installed(ctx context.Context, _ *browserv1.InstalledRequest) (*browserv1.InstalledResponse, error) {
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	response := &browserv1.InstalledResponse{}
	for _, program := range s.browser.Installed(cfg) {
		response.Programs = append(response.Programs, &browserv1.Program{Title: program.Title, Path: program.Path, Key: program.Key})
	}
	var profiles []browsertools.OwnProfile
	response.Browser, profiles = browsertools.OwnProfiles()
	for _, p := range profiles {
		response.Profiles = append(response.Profiles, &browserv1.OwnProfile{Folder: p.Folder, Name: p.Name, Last: p.Last})
	}
	return response, nil
}
