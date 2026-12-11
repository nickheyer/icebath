package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/browser"
	"github.com/nickheyer/icebath/v2/internal/server"
	browserv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/browser/v1/browserv1connect"
)

// streamAsker shows one-time code requests on a client's Codes stream.
type streamAsker struct {
	mu  sync.Mutex
	out browserv1connect.BrowserServiceCodesServerStream
	// Closed when the stream fails or the handler returns, so the offer is withdrawn and nothing more is sent.
	broken chan struct{}
	ended  bool
}

// errEnded refuses a send after the stream ended.
var errEnded = errors.New("The one-time code stream ended.")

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

// AskCode streams ask to the client and, once the request settles, tells the client to withdraw its prompt.
func (a *streamAsker) AskCode(ctx context.Context, ask browser.CodeAsk) error {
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
	asker := &streamAsker{out: out, broken: make(chan struct{})}
	withdraw := s.host.Codes().OfferIn(cfg.Profile(), request.GetSession(), asker)
	defer withdraw()
	defer asker.end()
	if err := out.SendHeaders(); err != nil {
		return err
	}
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
	return &browserv1.CodeReply{Accepted: s.host.Codes().Submit(cfg.Profile(), request.GetId(), request.GetCode())}, nil
}
