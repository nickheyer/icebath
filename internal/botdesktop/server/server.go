// Package server serves DesktopService, the agent desktop over Connect, and holds the steps that /desktop shares with it.
package server

import (
	"cmp"
	"context"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/gorilla/websocket"
	"google.golang.org/protobuf/proto"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Maximum time an install waits for a sudo password.
const passwordWait = 5 * time.Minute

type service struct {
	config  *config.Config
	desktop *botdesktop.Desktop
	// Steps the RPCs share with /desktop
	verbs *Verbs

	// Viewer route upgrader. A web page on another origin never completes a viewer handshake.
	upgrader websocket.Upgrader

	mu sync.Mutex
	// Active install password prompts keyed by request ID.
	passwords map[string]chan string
	// Unspent viewer route tickets keyed by ticket.
	tickets map[string]ticket
	// Viewers the viewer route connects to the screen now, and when the last one left, which keep the server up (server.Attendant)
	viewers int
	viewed  time.Time
	// Installs started with a request ID, which a stream sent again with it follows, keyed by install.name, and their names in the order
	// they started
	installs map[string]*install
	started  []string

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	stops      server.Receipts[*botdesktopv1.StopReply]
	thumbnails server.Receipts[*botdesktopv1.ThumbnailReply]
	answers    server.Receipts[*botdesktopv1.PasswordReply]
	switches   server.Receipts[*botdesktopv1.SwitchReply]
	observes   server.Receipts[*botdesktopv1.ObserveReply]
}

// lasting returns the context the work of a request runs under: one the caller's leaving does not end when the request carries a
// request ID, so the first request finishes what it started and its repeat gets the answer.
func lasting(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// Register serves DesktopService on srv and returns the verbs for /desktop, which take the same steps as the RPCs.
func Register(srv *server.Server, cfg *config.Config, desktop *botdesktop.Desktop) *Verbs {
	verbs := &Verbs{desktop: desktop}
	srv.Register(&service{config: cfg, desktop: desktop, verbs: verbs, passwords: map[string]chan string{}, tickets: map[string]ticket{},
		upgrader: websocket.Upgrader{ReadBufferSize: viewChunk, WriteBufferSize: viewChunk, CheckOrigin: sameOrigin}})
	return verbs
}

func (s *service) Mount(services *connect.Server) {
	botdesktopv1connect.RegisterDesktopServiceHandler(services, s)
}

// Guards holds installing system packages as root and changing the sandbox image to the user's own word: an agent process never calls
// either RPC, and a program nothing shows to be the user's waits for /confirm.
func (s *service) Guards() map[string]string {
	return map[string]string{
		botdesktopv1connect.DesktopServiceInstallProcedure: server.CanLower,
		botdesktopv1connect.DesktopServiceSwitchProcedure:  server.CanLower,
	}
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

// shown converts st to the message DesktopService sends, with the actions and the state sentence for viewer.
func shown(st botdesktop.Status, viewer string) *botdesktopv1.Screen {
	out := &botdesktopv1.Screen{Profile: st.Profile, Supported: st.Supported, Installed: st.Installed, Missing: st.Missing, Running: st.Running,
		Pid: int32(st.PID), Display: st.Display, Socket: st.Socket, Geometry: st.Geometry, InstallCommand: st.Install, Browser: st.Browser,
		Blocker: st.Blocker, MemoryAvailableMb: int32(st.Available), MemoryLimitMb: int32(st.Limit), Placement: st.Placement, Sandbox: st.Sandbox,
		Lease: lease(st.Lease), Actions: st.Actions(viewer), State: st.Said(viewer), Sandboxed: st.Sandboxed, Runs: st.Runs()}
	if sw := st.Switch; sw != nil {
		out.ImageSwitch = &botdesktopv1.ImageSwitch{CurrentImage: sw.Current, TargetImage: sw.Target, Containers: int32(len(sw.Sandboxes))}
	}
	return out
}

func (s *service) Status(ctx context.Context, request *botdesktopv1.StatusRequest) (*botdesktopv1.Screen, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	return s.verbs.state(ctx, cfg, cmp.Or(request.GetViewer(), server.WindowID(ctx)))
}

func (s *service) Start(ctx context.Context, request *botdesktopv1.StartRequest) (*botdesktopv1.Screen, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if err := s.verbs.start(ctx, cfg); err != nil {
		return nil, err
	}
	return s.verbs.state(ctx, cfg, server.WindowID(ctx))
}

func (s *service) Stop(ctx context.Context, request *botdesktopv1.StopRequest) (*botdesktopv1.StopReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.stops.Once(ctx, cfg.Profile(), key, func() (*botdesktopv1.StopReply, error) {
		ctx := lasting(ctx, key)
		stopped, err := s.verbs.stop(ctx, cfg, request.GetForce())
		if err != nil {
			return nil, err
		}
		status, err := s.verbs.state(ctx, cfg, server.WindowID(ctx))
		if err != nil {
			return nil, err
		}
		return &botdesktopv1.StopReply{Stopped: stopped, Status: status}, nil
	})
}

func (s *service) Thumbnail(ctx context.Context, request *botdesktopv1.ThumbnailRequest) (*botdesktopv1.ThumbnailReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.thumbnails.Once(ctx, cfg.Profile(), key, func() (*botdesktopv1.ThumbnailReply, error) {
		path, data, withheld, err := s.verbs.shot(lasting(ctx, key), cfg)
		switch {
		case err != nil:
			return nil, err
		case withheld:
			return &botdesktopv1.ThumbnailReply{Suppressed: humanHasControl}, nil
		}
		return &botdesktopv1.ThumbnailReply{Path: path, Data: data}, nil
	})
}

func (s *service) Take(ctx context.Context, request *botdesktopv1.TakeRequest) (*botdesktopv1.Lease, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	l, err := s.verbs.take(cfg, cmp.Or(request.GetViewer(), server.WindowID(ctx)), request.GetReason())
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
	l, err := s.verbs.release(cfg, cmp.Or(request.GetViewer(), server.WindowID(ctx)), request.GetForce())
	if err != nil {
		return nil, err
	}
	return lease(l), nil
}

func (s *service) Install(ctx context.Context, request *botdesktopv1.InstallRequest, out botdesktopv1connect.DesktopServiceInstallServerStream) error {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	key := request.GetRequestId()
	run, first := s.begun(cfg.Profile(), key)
	if !first {
		return run.follow(ctx, out.Send, s.asking)
	}
	command, err := s.verbs.installing(cfg, server.Here(ctx))
	if err != nil {
		// A refused install leaves nothing behind, so the same request ID sent again asks again.
		s.forget(run)
		run.close(err)
		return err
	}
	// The stream follows the install like a stream sent again with its request ID does, so the install never waits on it.
	followed := make(chan error, 1)
	go func() { followed <- run.follow(ctx, out.Send, s.asking) }()
	run.add(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Command{Command: command}})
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
		run.add(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Password{Password: id}})
		// An install without a request ID is cancelled when its stream ends. One with a request ID waits for a stream sent again with
		// it to answer.
		var left <-chan struct{}
		if key == "" {
			left = ctx.Done()
		}
		select {
		case given := <-answer:
			return given, nil
		case <-left:
		case <-time.After(passwordWait):
		}
		return "", nil
	}
	line := func(text string) {
		run.add(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Line{Line: text}})
	}
	// Keep installation running even if the streaming client disconnects.
	installed := s.verbs.install(context.WithoutCancel(ctx), cfg, password, line)
	status, err := s.verbs.state(context.WithoutCancel(ctx), cfg, server.WindowID(ctx))
	if err == nil {
		run.add(&botdesktopv1.InstallEvent{Kind: &botdesktopv1.InstallEvent_Done{Done: &botdesktopv1.InstallDone{Code: int32(installed.Code),
			Status: status, Reason: installed.Reason, Log: installed.Log}}})
	}
	run.close(err)
	return <-followed
}

// asking reports whether the install password ask id still waits for its answer.
func (s *service) asking(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.passwords[id] != nil
}

func (s *service) Password(ctx context.Context, request *botdesktopv1.PasswordRequest) (*botdesktopv1.PasswordReply, error) {
	if !server.Here(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, "Install passwords can only be entered from a client on the computer that runs icebath.")
	}
	return s.answers.Once(ctx, request.GetId(), request.GetRequestId(), func() (*botdesktopv1.PasswordReply, error) {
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
	})
}

func (s *service) Switch(ctx context.Context, request *botdesktopv1.SwitchRequest) (*botdesktopv1.SwitchReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.switches.Once(ctx, cfg.Profile(), key, func() (*botdesktopv1.SwitchReply, error) {
		ctx := lasting(ctx, key)
		image, err := s.verbs.switchImage(ctx, cfg, request.GetApprove())
		if err != nil {
			return nil, err
		}
		status, err := s.verbs.state(ctx, cfg, server.WindowID(ctx))
		if err != nil {
			return nil, err
		}
		return &botdesktopv1.SwitchReply{Image: image, Status: status}, nil
	})
}

// Watch sends the desktop's state at once and again after every change to the desktop or to its lease. Changes heard while a state is
// read and sent fold into one more read, since every read takes the whole state, and a state equal to the last one sent is not sent
// again.
func (s *service) Watch(ctx context.Context, request *botdesktopv1.WatchRequest, out botdesktopv1connect.DesktopServiceWatchServerStream) error {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return err
	}
	viewer := cmp.Or(request.GetViewer(), server.WindowID(ctx))
	stale := make(chan struct{}, 1)
	// Listening starts before the first read, so a change made while it runs is never missed.
	stop := s.desktop.Listen(cfg, func(of *config.Config, _ botdesktop.Event) {
		if of.Profile() != cfg.Profile() {
			return
		}
		select {
		case stale <- struct{}{}:
		default:
		}
	})
	defer stop()
	var last *botdesktopv1.Screen
	for {
		status, err := s.verbs.state(ctx, cfg, viewer)
		if err != nil {
			return err
		}
		if !proto.Equal(status, last) {
			if err := out.Send(status); err != nil {
				return err
			}
			last = status
		}
		select {
		case <-ctx.Done():
			return nil
		case <-stale:
		}
	}
}
