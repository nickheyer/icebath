// Package server implements the BrowserService Connect RPC handler, and the verbs it shares with /browser.
package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/config"
	browsertools "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/tools/browser/tools"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

// Verbs is what BrowserService does to the agent's browser, shared with /browser so the RPCs and the slash command run the same code.
type Verbs struct {
	browser *browsertools.Browser
	host    *browser.Browser
}

type service struct {
	config     *config.Config
	browser    *browsertools.Browser
	host       *browser.Browser
	windows    *server.Windows
	codesMu    sync.Mutex
	codeAskers map[string]map[*streamAsker]struct{}
	// What BrowserService does that /browser does too.
	verbs *Verbs
	// Answers of the CloseProfile and Code requests that carried a request ID
	closed server.Receipts[*browserv1.CloseProfileResponse]
	coded  server.Receipts[*browserv1.CodeReply]
}

// Register mounts BrowserService and returns its verbs, which /browser runs too.
func Register(registry *server.Registry, cfg *config.Config, b *browsertools.Browser, host *browser.Browser, windows *server.Windows) *Verbs {
	verbs := &Verbs{browser: b, host: host}
	registry.Register(&service{config: cfg, browser: b, host: host, windows: windows, verbs: verbs})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	browserv1connect.RegisterBrowserServiceHandler(services, s)
}

// Guards keeps connecting the agent to a browser already open, with every site its user is signed in to, to the user, as a
// ConfigService write of the browser address it saves (browser.cdp_url) is kept. Disconnecting only takes the browser away.
func (s *service) Guards() map[string]string {
	return map[string]string{
		browserv1connect.BrowserServiceConnectProcedure: server.CanLower,
	}
}

func (s *service) Status(ctx context.Context, request *browserv1.StatusRequest) (*browserv1.StatusResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Status(cfg), nil
}

// Status says whether the agent's browser tools are attached to a browser of the user's, at which address (with query keys, path
// tokens and passwords masked), and which environment variable holds the address when one does.
func (v *Verbs) Status(cfg *config.Config) *browserv1.StatusResponse {
	return &browserv1.StatusResponse{Connected: v.browser.Endpoint(cfg) != "", Url: browsertools.Masked(cfg, v.browser.Shown(cfg)),
		Variable: v.browser.Holder(cfg)}
}

func (s *service) Connect(ctx context.Context, request *browserv1.ConnectRequest, out browserv1connect.BrowserServiceConnectServerStream) error {
	if !server.Local(ctx) {
		return hostOnly("connected")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	var sent error
	connected, err := s.verbs.Connect(ctx, cfg, request.GetUrl(), func(message, level string) {
		if sent == nil {
			sent = out.Send(&browserv1.ConnectEvent{Event: &browserv1.ConnectEvent_Progress{Progress: &browserv1.Progress{Message: message, Level: level}}})
		}
	})
	if err != nil {
		return err
	}
	if sent != nil {
		return sent
	}
	return out.Send(&browserv1.ConnectEvent{Event: &browserv1.ConnectEvent_Connected{Connected: connected}})
}

// hostOnly refuses a caller that is not a client on the server's computer what it asked of the browser there, done saying what.
func hostOnly(done string) error {
	return connect.NewError(connect.CodePermissionDenied, "A browser on the server's computer can only be "+done+" from a client on that "+
		"computer.")
}

// Connect attaches the agent's browser tools to the debuggable browser at address, the local debugging port when address is empty,
// starting it when it is not running, and saves the address in the profile's settings. say is told each step. Only a client on the
// server's computer connects one, for a profile that is not hosted.
func (v *Verbs) Connect(ctx context.Context, cfg *config.Config, address string, say func(message, level string)) (*browserv1.Connected, error) {
	if !server.Local(ctx) {
		return nil, hostOnly("connected")
	}
	if tools.HostedProfile(cfg) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Connecting a browser on the server's computer is not available for a hosted "+
			"profile.")
	}
	connected, endpoint, err := v.browser.Connect(ctx, cfg, address, say)
	// Mask credentials in both the returned URL and note before sending to clients.
	if bad, ok := errors.AsType[*browsertools.BadAddress](err); ok {
		return nil, connect.NewError(connect.CodeInvalidArgument, bad.Error())
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err.Error())
	}
	shown := browsertools.Masked(cfg, endpoint)
	note := "Connected to your browser at " + shown + ". Agent sessions will browse there."
	if !connected {
		note = "Browser is not connected yet. The steps before this say why."
	}
	return &browserv1.Connected{Connected: connected, Url: shown, Note: note}, nil
}

func (s *service) Disconnect(ctx context.Context, request *browserv1.DisconnectRequest) (*browserv1.DisconnectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Disconnect(ctx, cfg)
}

// Disconnect detaches the agent's browser tools from the browser they are attached to and clears the saved address.
func (v *Verbs) Disconnect(ctx context.Context, cfg *config.Config) (*browserv1.DisconnectResponse, error) {
	note, held, err := v.browser.Disconnect(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &browserv1.DisconnectResponse{Note: note, Held: held}, nil
}

func (s *service) CloseProfile(ctx context.Context, request *browserv1.CloseProfileRequest) (*browserv1.CloseProfileResponse, error) {
	if !server.Local(ctx) {
		return nil, hostOnly("closed")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + request.GetBrowser()
	return s.closed.Once(ctx, scope, request.GetRequestId(), func() (*browserv1.CloseProfileResponse, error) {
		return s.verbs.CloseProfile(ctx, cfg, request.GetBrowser())
	})
}

// CloseProfile closes the user's own browser named (a Program.key, the default browser when empty) on the server's computer, so its
// profile and sign-ins can be copied for the agent. Only a client on the server's computer closes one, for a profile that is not hosted.
func (v *Verbs) CloseProfile(ctx context.Context, cfg *config.Config, named string) (*browserv1.CloseProfileResponse, error) {
	if !server.Local(ctx) {
		return nil, hostOnly("closed")
	}
	if tools.HostedProfile(cfg) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Closing a browser on the server's computer is not available for a hosted "+
			"profile.")
	}
	closed, message := v.browser.CloseProfile(cfg, named)
	return &browserv1.CloseProfileResponse{Closed: closed, Message: message}, nil
}

func (s *service) Services(ctx context.Context, request *browserv1.ServicesRequest) (*browserv1.ServicesResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.Services(ctx, cfg), nil
}

// Services lists the places the agent's browser can run (this computer, cloud services, extensions), how each stands, and which one
// the profile chose.
func (v *Verbs) Services(ctx context.Context, cfg *config.Config) *browserv1.ServicesResponse {
	response := &browserv1.ServicesResponse{}
	if chosen, picked := browser.Chosen(cfg); picked {
		response.Chosen = chosen
	}
	for _, place := range v.host.Places(ctx, cfg) {
		response.Services = append(response.Services, &browserv1.Service{Name: place.Name, Title: place.Title, About: place.About, State: place.State,
			Ready: place.Ready, Section: place.Section, Chosen: place.Chosen, Keys: place.Keys, Group: place.Group, Watch: place.Watch,
			Cost: place.Cost})
	}
	return response
}

func (s *service) Installed(ctx context.Context, _ *browserv1.InstalledRequest) (*browserv1.InstalledResponse, error) {
	if !server.Local(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, "The browsers installed on the server's computer can only be listed from a "+
			"client on that computer.")
	}
	cfg, err := server.Profile(ctx, s.config, "")
	if err != nil {
		return nil, err
	}
	if tools.HostedProfile(cfg) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Installed host browsers are not available for a hosted profile.")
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
