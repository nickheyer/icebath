package server

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/botdesktop"
	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	botdesktopv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/botdesktop/v1/botdesktopv1connect"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// ViewPath is the WebSocket viewer route. A viewer that cannot send headers (noVNC owns its socket) opens it with the single-use
// ticket Observe issues, passed as the ticket query parameter. A logged URL is spent by the time anyone reads it.
const ViewPath = "/v1/desktop/view"

// Viewer bridge limits: how long a ticket opens the route, how many screen bytes go out per message, and the largest message a
// viewer may send. RFB client messages are at most a quarter MiB (a full clipboard or encoding list), so a larger message is refused
// before it is buffered.
const (
	ticketLife = 30 * time.Second
	viewChunk  = 64 * 1024
	viewFrame  = 1 << 20
)

// View end reasons sent to Connect viewers.
const (
	endControlTaken = "control_taken"
	endDesktopGone  = "desktop_gone"
	endProtocol     = "protocol"
)

// WebSocket close codes the viewer route sends, so a client can tell a takeover (watch again) from a stopped screen or a spent ticket.
const (
	closeControlTaken = 4000
	closeDesktopGone  = 4001
	closeBadTicket    = 4401
)

// ticket binds a single-use viewer route admission to one profile and viewer.
type ticket struct {
	config  *config.Config
	viewer  string
	expires time.Time
}

// sameOrigin admits a viewer upgrade without an Origin (a native client) or with a non-web origin (file, app or null, sent by a
// packaged client), and a web page only when its origin is the very host the upgrade targets, so a page on another site or on
// another local port never completes a viewer handshake. The single-use ticket stays the admission for every caller.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	from, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if from.Scheme != "http" && from.Scheme != "https" {
		return true
	}
	return from.Host != "" && strings.EqualFold(from.Host, r.Host)
}

// Observe issues a single-use ticket that lets one viewer open the WebSocket viewer route to a running desktop. The viewer is the one
// the request gives, or the calling window when that is empty, or a fresh viewer for a call from no window.
func (s *service) Observe(ctx context.Context, request *botdesktopv1.ObserveRequest) (*botdesktopv1.ObserveReply, error) {
	cfg, err := s.profile(ctx, request.GetProfile())
	if err != nil {
		return nil, err
	}
	scope := cfg.Profile() + "\x00" + cmp.Or(request.GetViewer(), server.WindowID(ctx))
	return s.observes.Once(ctx, scope, request.GetRequestId(), func() (*botdesktopv1.ObserveReply, error) {
		running, err := s.desktop.Running(ctx, cfg)
		if err != nil {
			return nil, refusal(err)
		}
		if !running {
			return nil, refusal(errors.New("This profile's agent desktop is not running. Start it with /desktop start."))
		}
		viewer := cmp.Or(request.GetViewer(), server.WindowID(ctx), strs.Token(16))
		status, err := s.verbs.state(ctx, cfg, viewer)
		if err != nil {
			return nil, err
		}
		key := strs.Token(32)
		now := time.Now()
		s.mu.Lock()
		for k, t := range s.tickets {
			if now.After(t.expires) {
				delete(s.tickets, k)
			}
		}
		s.tickets[key] = ticket{config: cfg, viewer: viewer, expires: now.Add(ticketLife)}
		s.mu.Unlock()
		return &botdesktopv1.ObserveReply{Ticket: key, Path: ViewPath, Viewer: viewer, Status: status, ExpiresIn: int32(ticketLife / time.Second)}, nil
	})
}

// spend consumes key, returning its admission when it exists and has not expired.
func (s *service) spend(key string) (ticket, bool) {
	if key == "" {
		return ticket{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tickets[key]
	delete(s.tickets, key)
	return t, ok && time.Now().Before(t.expires)
}

// View bridges a Connect viewer to the screen's RFB connection through the lease-gated input filter. The screen pump is stopped and
// waited for before the last message and before the handler returns, so nothing is sent on the stream after either. The receive pump
// ends when the transport closes the request at return.
func (s *service) View(ctx context.Context, stream botdesktopv1connect.DesktopServiceViewServerStream) error {
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	open := first.GetOpen()
	if open == nil {
		return connect.NewError(connect.CodeInvalidArgument, "The first viewer message must open the stream with the desktop and the viewer.")
	}
	viewer := cmp.Or(open.GetViewer(), server.WindowID(ctx))
	if viewer == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Viewing the agent desktop needs a viewer ID, or a call from a window that sends "+
			"Icebath-Window.")
	}
	cfg, err := s.profile(ctx, open.GetProfile())
	if err != nil {
		return err
	}
	// The transport checks a profile-scoped ticket against a request's top-level profile only, and this one sits inside the opening
	// message, so the screen's profile is checked here.
	if grant, ok := server.Granted(ctx); ok && !grant.Reaches(cfg.Profile()) {
		return connect.NewError(connect.CodePermissionDenied, "This connection's ticket is for profile "+grant.Profile+", not "+cfg.Profile()+".")
	}
	end := func(reason, detail string) error {
		return stream.Send(&botdesktopv1.ViewOutput{Kind: &botdesktopv1.ViewOutput_End{End: &botdesktopv1.ViewEnd{Reason: reason, Detail: detail}}})
	}
	v, err := s.desktop.Attach(ctx, cfg, viewer)
	if err != nil {
		log.Warn().Str("profile", cfg.Profile()).Err(err).Msg("Agent desktop viewer could not reach the screen")
		return end(endDesktopGone, strs.Full(err.Error()))
	}
	var clean atomic.Bool
	// Each pump reports once: the end to send, or nil when the viewer left.
	ended := make(chan *botdesktopv1.ViewEnd, 2)
	var screen sync.WaitGroup
	screen.Go(func() {
		buf := make([]byte, viewChunk)
		for {
			n, err := v.Read(buf)
			if n > 0 {
				if stream.Send(&botdesktopv1.ViewOutput{Kind: &botdesktopv1.ViewOutput_Data{Data: buf[:n]}}) != nil {
					ended <- nil
					return
				}
			}
			if err != nil {
				ended <- &botdesktopv1.ViewEnd{Reason: endDesktopGone, Detail: botdesktop.ErrNotRunning.Error()}
				return
			}
		}
	})
	go func() {
		for {
			in, err := stream.Receive()
			if err != nil {
				ended <- nil
				return
			}
			if in.GetClose() {
				clean.Store(true)
				ended <- nil
				return
			}
			if data := in.GetData(); len(data) > 0 {
				if _, err := v.Write(data); err != nil {
					if gate, ok := errors.AsType[*botdesktop.GateError](err); ok {
						ended <- &botdesktopv1.ViewEnd{Reason: endProtocol, Detail: gate.Error()}
					} else {
						ended <- &botdesktopv1.ViewEnd{Reason: endDesktopGone, Detail: botdesktop.ErrNotRunning.Error()}
					}
					return
				}
			}
		}
	}()
	var last *botdesktopv1.ViewEnd
	select {
	case <-ctx.Done():
	case last = <-ended:
	case <-v.Evicted():
		last = &botdesktopv1.ViewEnd{Reason: endControlTaken, Detail: "Another viewer took control of the agent desktop. Watch again, or take control back."}
	}
	if err := v.Close(clean.Load()); err != nil {
		log.Debug().Str("profile", cfg.Profile()).Err(err).Msg("Agent desktop viewer close failed")
	}
	screen.Wait()
	if last != nil && ctx.Err() == nil {
		return end(last.Reason, last.Detail)
	}
	return nil
}

// Routes mounts the WebSocket viewer route. It is not keyed: the single-use ticket Observe issued over the authenticated service is
// the admission, because a browser viewer cannot add an authorization header to its socket.
func (s *service) Routes(mux *http.ServeMux, _ func(http.Handler) http.Handler) {
	mux.HandleFunc("GET "+ViewPath, s.viewSocket)
}

// Attended reports the viewers the viewer route connects to the screen now, and when the last one left, so the server stays up while
// someone watches the desktop over it (server.Attendant). A viewer over View is a window stream, which the server counts already.
func (s *service) Attended() (int, time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.viewers, s.viewed
}

// viewSocket bridges a WebSocket viewer to the screen. Ticket and screen refusals arrive after the upgrade as close codes, so the
// client can tell "observe again" from "the screen is gone". Both pumps are stopped and waited for before it returns.
func (s *service) viewSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := s.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(viewFrame)
	// WriteControl may run beside the screen pump's writes, so a close frame never waits behind a viewer that stopped reading.
	shut := func(code int, reason string) {
		conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, strs.Head(reason, 120)), time.Now().Add(time.Second))
	}
	t, ok := s.spend(r.URL.Query().Get("ticket"))
	if !ok {
		shut(closeBadTicket, "The viewer ticket is missing, expired or already used.")
		return
	}
	v, err := s.desktop.Attach(r.Context(), t.config, t.viewer)
	if err != nil {
		log.Warn().Str("profile", t.config.Profile()).Err(err).Msg("Agent desktop viewer could not reach the screen")
		shut(closeDesktopGone, botdesktop.ErrNotRunning.Error())
		return
	}
	// A viewer the ticket admitted keeps the server up while it watches, and its leaving counts as the last activity. A request without
	// a valid ticket never counts, so nobody keeps the server awake through this open route.
	s.mu.Lock()
	s.viewers++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.viewers--
		s.viewed = time.Now()
		s.mu.Unlock()
	}()
	var clean atomic.Bool
	type stop struct {
		code   int
		reason string
	}
	ended := make(chan *stop, 2)
	var pumps sync.WaitGroup
	pumps.Go(func() {
		buf := make([]byte, viewChunk)
		for {
			n, err := v.Read(buf)
			if n > 0 {
				if conn.WriteMessage(websocket.BinaryMessage, buf[:n]) != nil {
					ended <- nil
					return
				}
			}
			if err != nil {
				ended <- &stop{closeDesktopGone, botdesktop.ErrNotRunning.Error()}
				return
			}
		}
	})
	pumps.Go(func() {
		for {
			kind, data, err := conn.ReadMessage()
			if err != nil {
				// 1000 and 1001 mean the viewer closed its window. Anything else is a dropped link that keeps the human's control.
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					clean.Store(true)
				}
				ended <- nil
				return
			}
			if kind != websocket.BinaryMessage {
				ended <- &stop{websocket.CloseUnsupportedData, "RFB is binary."}
				return
			}
			if _, err := v.Write(data); err != nil {
				if gate, ok := errors.AsType[*botdesktop.GateError](err); ok {
					ended <- &stop{websocket.CloseUnsupportedData, gate.Error()}
				} else {
					ended <- &stop{closeDesktopGone, botdesktop.ErrNotRunning.Error()}
				}
				return
			}
		}
	})
	select {
	case <-r.Context().Done():
	case e := <-ended:
		if e != nil {
			shut(e.code, e.reason)
		}
	case <-v.Evicted():
		shut(closeControlTaken, "control-taken")
	}
	if err := v.Close(clean.Load()); err != nil {
		log.Debug().Str("profile", t.config.Profile()).Err(err).Msg("Agent desktop viewer close failed")
	}
	conn.Close()
	pumps.Wait()
}
