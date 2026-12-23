package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/browser"
	"github.com/lotekrelay/icebath/v2/internal/server"
	browserv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

// streamAsker shows one-time code requests on a client's Codes stream.
type streamAsker struct {
	mu  sync.Mutex
	out browserv1connect.BrowserServiceCodesServerStream
	// Closed when the stream fails or the handler returns, so the offer is withdrawn and nothing more is sent.
	broken chan struct{}
	ended  bool
	// Reports whether the window still accepts browser one-time code requests.
	accepts func() bool
}

// errEnded refuses a send after the stream ended.
var errEnded = errors.New("The one-time code stream ended.")

// errNotHandled refuses prompt delivery after a window drops browser one-time code support.
var errNotHandled = errors.New("The window no longer accepts browser one-time code prompts.")

func (a *streamAsker) send(ask *browserv1.CodeAsk) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.ended {
		return errEnded
	}
	err := a.out.Send(ask)
	if err != nil {
		a.ended = true
		close(a.broken)
	}
	return err
}

// end stops all further sends.
func (a *streamAsker) end() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.ended {
		a.ended = true
		close(a.broken)
	}
}

// closed reports whether the stream has ended.
func (a *streamAsker) closed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ended
}

// AskCode streams ask to the client and, once the request settles, tells the client to withdraw its prompt.
func (a *streamAsker) AskCode(ctx context.Context, ask browser.CodeAsk) error {
	if !a.accepts() {
		return errNotHandled
	}
	shown := &browserv1.CodeAsk{Id: ask.ID, Profile: ask.Profile, Session: ask.Session, Site: ask.Site, Hint: ask.Hint,
		Deadline: float64(ask.Deadline.UnixNano()) / 1e9}
	if err := a.send(shown); err != nil {
		return err
	}
	go func() {
		select {
		case <-ctx.Done():
			a.send(&browserv1.CodeAsk{Id: ask.ID, Profile: ask.Profile, Session: ask.Session, Ended: true})
		case <-a.broken:
		}
	}()
	return nil
}

// Offers declares the browser one-time code request capability for capability negotiation.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestBrowserCode}}
}

// acceptsCodes reports whether window may be sent browser one-time code requests.
func (s *service) acceptsCodes(window string) bool {
	return s.windows.Accepts(window, server.RequestBrowserCode)
}

// trackCodeAsker records asker under window until the returned cleanup function runs.
func (s *service) trackCodeAsker(window string, asker *streamAsker) func() {
	s.codesMu.Lock()
	if s.codeAskers == nil {
		s.codeAskers = map[string]map[*streamAsker]struct{}{}
	}
	if s.codeAskers[window] == nil {
		s.codeAskers[window] = map[*streamAsker]struct{}{}
	}
	s.codeAskers[window][asker] = struct{}{}
	s.codesMu.Unlock()
	return func() {
		s.codesMu.Lock()
		if group := s.codeAskers[window]; group != nil {
			delete(group, asker)
			if len(group) == 0 {
				delete(s.codeAskers, window)
			}
		}
		s.codesMu.Unlock()
	}
}

// CapabilitiesChanged ends the one-time code streams of a window that stopped accepting browser one-time code requests. Each stream
// that ends withdraws its offer, so a request it was showing moves on to the next window that offers the session.
func (s *service) CapabilitiesChanged(window string) {
	if s.acceptsCodes(window) {
		return
	}
	s.codesMu.Lock()
	var askers []*streamAsker
	for asker := range s.codeAskers[window] {
		askers = append(askers, asker)
	}
	s.codesMu.Unlock()
	for _, asker := range askers {
		asker.end()
	}
}

// Codes offers the calling client as a private one-time code prompt for a session of the request's profile until the stream ends. The
// offer is confined to that profile, which a profile-scoped connection cannot name beyond its own.
func (s *service) Codes(ctx context.Context, request *browserv1.CodesRequest, out browserv1connect.BrowserServiceCodesServerStream) error {
	if request.GetSession() == "" {
		return connect.NewError(connect.CodeInvalidArgument, "Collecting one-time codes needs the agent session ID.")
	}
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return err
	}
	window := server.WindowID(ctx)
	asker := &streamAsker{out: out, broken: make(chan struct{}), accepts: func() bool { return s.acceptsCodes(window) }}
	// The stream is tracked before the window is checked, so a window that drops the request kind in between still ends it.
	defer s.trackCodeAsker(window, asker)()
	if !asker.accepts() {
		return connect.NewError(connect.CodeFailedPrecondition, "This window did not declare support for browser one-time code requests.")
	}
	if err := out.SendHeaders(); err != nil {
		return err
	}
	if asker.closed() {
		return nil
	}
	withdraw := s.host.Codes().OfferIn(cfg.Profile(), request.GetSession(), asker)
	defer withdraw()
	defer asker.end()
	select {
	case <-ctx.Done():
	case <-asker.broken:
	}
	return nil
}

// Code delivers a one-time code to the browser vault call of the request's profile that is waiting on the request ID.
func (s *service) Code(ctx context.Context, request *browserv1.CodeRequest) (*browserv1.CodeReply, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	if !s.acceptsCodes(server.WindowID(ctx)) {
		return &browserv1.CodeReply{Accepted: false}, nil
	}
	return s.coded.Once(ctx, cfg.Profile()+"\x00"+request.GetId(), request.GetRequestId(), func() (*browserv1.CodeReply, error) {
		return &browserv1.CodeReply{Accepted: s.host.Codes().Submit(cfg.Profile(), request.GetId(), request.GetCode())}, nil
	})
}
