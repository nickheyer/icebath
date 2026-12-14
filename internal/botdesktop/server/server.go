// Package server implements the Connect RPC service for managing agent desktops.
package server

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/gorilla/websocket"

	"github.com/nickheyer/icebath/v2/internal/botdesktop"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/tools"
	"github.com/nickheyer/icebath/v2/pkg/fsx"
	botdesktopv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Maximum time an install waits for a sudo password.
const passwordWait = 5 * time.Minute

type service struct {
	config  *config.Config
	desktop *botdesktop.Desktop

	// Viewer route upgrader; a web page on another origin never completes a viewer handshake.
	upgrader websocket.Upgrader

	mu sync.Mutex
	// Active install password prompts keyed by request ID.
	passwords map[string]chan string
	// Unspent viewer route tickets keyed by ticket.
	tickets map[string]ticket
}

func Register(srv *server.Server, cfg *config.Config, desktop *botdesktop.Desktop) {
	srv.Register(&service{config: cfg, desktop: desktop, passwords: map[string]chan string{}, tickets: map[string]ticket{},
		upgrader: websocket.Upgrader{ReadBufferSize: viewChunk, WriteBufferSize: viewChunk, CheckOrigin: sameOrigin}})
}

func (s *service) Mount(services *connect.Server) {
	botdesktopv1connect.RegisterDesktopServiceHandler(services, s)
}

func here(ctx context.Context) bool {
	if _, granted := server.Granted(ctx); granted || server.Own(ctx) {
		return true
	}
	info, ok := connect.CallInfoForServerContext(ctx)
	return ok && info.PeerAddr == ""
}

// profile resolves the target profile configuration from request, window context, or active profile.
func (s *service) profile(ctx context.Context, name string) (*config.Config, error) {
	return server.Profile(ctx, s.config, name)
}

// refusal converts a desktop error into a FailedPrecondition Connect error.
func refusal(err error) error {
	return connect.NewError(connect.CodeFailedPrecondition, err.Error())
}

func lease(l botdesktop.Lease) *botdesktopv1.Lease {
	return &botdesktopv1.Lease{Holder: l.Holder, ViewerHash: l.Hash(), Since: l.Since, Reason: l.Reason, Epoch: l.Epoch}
}

func screen(st botdesktop.Status) *botdesktopv1.Screen {
	out := &botdesktopv1.Screen{Profile: st.Profile, Supported: st.Supported, Installed: st.Installed, Missing: st.Missing, Running: st.Running,
		Pid: int32(st.PID), Display: st.Display, Socket: st.Socket, Geometry: st.Geometry, InstallCommand: st.Install, Browser: st.Browser,
		Blocker: st.Blocker, MemoryAvailableMb: int32(st.Available), MemoryLimitMb: int32(st.Limit), Placement: st.Placement, Sandbox: st.Sandbox, Lease: lease(st.Lease)}
	if sw := st.Switch; sw != nil {
		out.ImageSwitch = &botdesktopv1.ImageSwitch{CurrentImage: sw.Current, TargetImage: sw.Target, Containers: int32(len(sw.Sandboxes))}
	}
	return out
}

func (s *service) status(ctx context.Context, cfg *config.Config) (*botdesktopv1.Screen, error) {
	st, err := s.desktop.Status(ctx, cfg)
	if err != nil {
		return nil, refusal(err)
	}
	return screen(st), nil
}

func (s *service) Status(ctx context.Context, request *botdesktopv1.StatusRequest) (*botdesktopv1.Screen, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.status(ctx, cfg)
}

func (s *service) Start(ctx context.Context, request *botdesktopv1.StartRequest) (*botdesktopv1.Screen, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if _, err := s.desktop.Start(ctx, cfg, botdesktop.DefaultWait); err != nil {
		return nil, refusal(err)
	}
	return s.status(ctx, cfg)
}

func (s *service) Stop(ctx context.Context, request *botdesktopv1.StopRequest) (*botdesktopv1.StopReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	l, err := s.desktop.Release(cfg, botdesktop.Handback{Unless: !request.GetForce()})
	if err != nil {
		return nil, err
	}
	if l.Holder == botdesktop.Human {
		return nil, connect.NewError(connect.CodePermissionDenied, "A human is using the agent desktop. Use force to stop it anyway.")
	}
	stopped, err := s.desktop.Stop(ctx, cfg, nil)
	if err != nil {
		return nil, refusal(err)
	}
	status, err := s.status(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &botdesktopv1.StopReply{Stopped: stopped, Status: status}, nil
}

func (s *service) Thumbnail(ctx context.Context, request *botdesktopv1.ThumbnailRequest) (*botdesktopv1.ThumbnailReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	withheld := &botdesktopv1.ThumbnailReply{Suppressed: "human_has_control"}
	before := s.desktop.Lease(cfg)
	if before.Holder == botdesktop.Human {
		return withheld, nil
	}
	shot, err := s.desktop.Thumbnail(ctx, cfg, botdesktop.ThumbWidth, botdesktop.ThumbHeight, botdesktop.ThumbQuality)
	if err != nil {
		return nil, refusal(err)
	}
	if s.desktop.Epoch(cfg) != before.Epoch {
		return withheld, nil
	}
	if len(shot) == 0 {
		return &botdesktopv1.ThumbnailReply{}, nil
	}
	path := filepath.Join(cfg.ProfileDir(cfg.Profile()), "cache", "images", "img_"+strs.Random(6)+".jpg")
	if err := fsx.Write(path, shot, 0o600); err != nil {
		return nil, err
	}
	return &botdesktopv1.ThumbnailReply{Path: path, Data: shot}, nil
}

func (s *service) Take(ctx context.Context, request *botdesktopv1.TakeRequest) (*botdesktopv1.Lease, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if request.GetViewer() == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Taking control needs a viewer ID.")
	}
	l, err := s.desktop.Take(cfg, request.GetViewer(), request.GetReason())
	if err != nil {
		return nil, err
	}
	return lease(l), nil
}

func (s *service) Release(ctx context.Context, request *botdesktopv1.ReleaseRequest) (*botdesktopv1.Lease, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	h := botdesktop.Handback{}
	if !request.GetForce() {
		if request.GetViewer() == "" {
			return nil, connect.NewError(connect.CodeInvalidArgument, "Returning control requires the controlling viewer ID or force.")
		}
		h.Viewer = request.GetViewer()
	}
	l, err := s.desktop.Release(cfg, h)
	if err != nil {
		return nil, err
	}
	if l.Holder == botdesktop.Human {
		return nil, connect.NewError(connect.CodePermissionDenied, "Another viewer controls the agent desktop. Use force to take control.")
	}
	return lease(l), nil
}

func (s *service) Install(ctx context.Context, request *botdesktopv1.InstallRequest, out botdesktopv1connect.DesktopServiceInstallServerStream) error {
	if !here(ctx) {
		return connect.NewError(connect.CodePermissionDenied, "Agent desktop packages can only be installed from a client on the computer that runs icebath.")
	}
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	if tools.HostedProfile(cfg) {
		return connect.NewError(connect.CodePermissionDenied, "Agent desktop host installation is not available for a hosted profile.")
	}
	if !botdesktop.Supported() {
		return refusal(errors.New("The agent desktop is only supported on Linux."))
	}
	if s.desktop.InSandbox(cfg) {
		return refusal(errors.New("This profile's agent desktop runs inside the command sandbox, so nothing needs to be installed on this host. " +
			"Use a sandbox image with desktop support, such as the icebath-built image."))
	}
	command := botdesktop.InstallCommand()
	if command == "" {
		return refusal(errors.New("No supported package manager found (apt-get, dnf, or pacman)."))
	}
	if err := s.desktop.Claim(cfg); err != nil {
		return refusal(err)
	}
	var mu sync.Mutex
	send := func(event *botdesktopv1.InstallEvent) {
		mu.Lock()
		defer mu.Unlock()
		if ctx.Err() == nil {
			out.Send(event)
		}
	}
	send(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Command{Command: command}})
	password := func() (string, error) {
		id := strs.Random(6)
		answer := make(chan string, 1)
		s.mu.Lock()
		s.passwords[id] = answer
		s.mu.Unlock()
		defer func() {
			s.mu.Lock()
			delete(s.passwords, id)
			s.mu.Unlock()
		}()
		send(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Password{Password: id}})
		select {
		case given := <-answer:
			return given, nil
		case <-ctx.Done():
		case <-time.After(passwordWait):
		}
		return "", nil
	}
	line := func(text string) { send(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Line{Line: text}}) }
	// Keep installation running even if the streaming client disconnects.
	installed, err := s.desktop.Install(context.WithoutCancel(ctx), cfg, true, password, line)
	if err != nil {
		installed = botdesktop.Installed{Code: 1, Reason: strs.Full(err.Error())}
	}
	status, err := s.status(context.WithoutCancel(ctx), cfg)
	if err != nil {
		return err
	}
	send(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Done{Done: &botdesktopv1.InstallDone{Code: int32(installed.Code), Status: status,
		Reason: installed.Reason, Log: installed.Log}}})
	return nil
}

func (s *service) Password(ctx context.Context, request *botdesktopv1.PasswordRequest) (*botdesktopv1.PasswordReply, error) {
	if !here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Install passwords can only be entered from a client on the computer that runs icebath.")
	}
	s.mu.Lock()
	answer := s.passwords[request.GetId()]
	s.mu.Unlock()
	if answer == nil {
		return nil, connect.NewError(connect.CodeNotFound, "No install is waiting for a password.")
	}
	select {
	case answer <- request.GetPassword():
	default:
	}
	return &botdesktopv1.PasswordReply{}, nil
}

func (s *service) Switch(ctx context.Context, request *botdesktopv1.SwitchRequest) (*botdesktopv1.SwitchReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	image, err := s.desktop.SwitchImage(ctx, cfg, request.GetApprove())
	if err != nil {
		return nil, refusal(err)
	}
	status, err := s.status(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &botdesktopv1.SwitchReply{Image: image, Status: status}, nil
}

func (s *service) Watch(ctx context.Context, request *botdesktopv1.WatchRequest, out botdesktopv1connect.DesktopServiceWatchServerStream) error {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	// Forward lease events in order and coalesce status updates since each Status call reads the full state.
	leases := make(chan botdesktop.Lease, 16)
	stale := make(chan struct{}, 1)
	stop := s.desktop.Listen(cfg, func(of *config.Config, event botdesktop.Event) {
		if of.Profile() != cfg.Profile() {
			return
		}
		if event.Kind == botdesktop.Leased {
			select {
			case leases <- event.Lease:
			default:
			}
			return
		}
		select {
		case stale <- struct{}{}:
		default:
		}
	})
	defer stop()
	for {
		change := &botdesktopv1.Change{}
		select {
		case <-ctx.Done():
			return nil
		case l := <-leases:
			change.Kind = &botdesktopv1.Change_Lease{Lease: lease(l)}
		case <-stale:
			status, err := s.status(ctx, cfg)
			if err != nil {
				return err
			}
			change.Kind = &botdesktopv1.Change_Status{Status: status}
		}
		if err := out.Send(change); err != nil {
			return err
		}
	}
}
