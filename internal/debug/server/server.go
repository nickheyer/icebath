package server

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/debug"
	"github.com/lotekrelay/icebath/v2/internal/server"
	debugv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/debug/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/debug/v1/debugv1connect"
)

type service struct {
	config *config.Config
	debug  *debug.Debug

	// Answers of the requests that carried a request ID, one Receipts for each call that takes one
	collected server.Receipts[*debugv1.CollectResponse]
	shared    server.Receipts[*debugv1.ShareResponse]
	deleted   server.Receipts[*debugv1.DeleteResponse]
}

// lasting returns the context the work of a request runs under: one the caller's leaving does not end when the request carries a
// request ID, so the first request finishes what it started and its repeat gets the answer.
func lasting(ctx context.Context, key string) context.Context {
	if key == "" {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

func Register(host *server.Server, cfg *config.Config, dg *debug.Debug) {
	host.Register(&service{config: cfg, debug: dg})
}

func (s *service) Mount(services *connect.Server) {
	debugv1connect.RegisterDebugServiceHandler(services, s)
}

func (s *service) Collect(ctx context.Context, request *debugv1.CollectRequest) (*debugv1.CollectResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.collected.Once(ctx, cfg.Profile(), key, func() (*debugv1.CollectResponse, error) {
		ctx := lasting(ctx, key)
		var bundle debug.Bundle
		if request.GetFull() {
			bundle = s.debug.Collect(ctx, cfg, int(request.GetLines()), request.GetAlone(), debug.SharedLogs(ctx))
		} else {
			bundle = s.debug.Summarize(ctx, cfg, int(request.GetLines()))
		}
		response := &debugv1.CollectResponse{Token: bundle.Token, Notice: s.debug.Notice(bundle.Full), Full: bundle.Full}
		for _, part := range bundle.Parts {
			response.Parts = append(response.Parts, &debugv1.Part{Title: part.Title, Text: part.Text})
		}
		return response, nil
	})
}

func (s *service) Share(ctx context.Context, request *debugv1.ShareRequest) (*debugv1.ShareResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.shared.Once(ctx, cfg.Profile()+"\x00"+request.GetToken(), key, func() (*debugv1.ShareResponse, error) {
		// Share errors are returned as FailedPrecondition with the underlying message.
		shared, err := s.debug.Share(lasting(ctx, key), cfg, request.GetToken())
		if err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error())
		}
		return &debugv1.ShareResponse{Links: links(shared.Links), Failures: shared.Failures}, nil
	})
}

func (s *service) Delete(ctx context.Context, request *debugv1.DeleteRequest) (*debugv1.DeleteResponse, error) {
	cfg, err := server.Profile(ctx, s.config, request.GetProfile())
	if err != nil {
		return nil, err
	}
	key := request.GetRequestId()
	return s.deleted.Once(ctx, cfg.Profile(), key, func() (*debugv1.DeleteResponse, error) {
		response := &debugv1.DeleteResponse{}
		for _, deleted := range s.debug.Delete(lasting(ctx, key), cfg, request.GetAddresses()) {
			response.Deleted = append(response.Deleted, &debugv1.Deleted{Address: deleted.Address, Done: deleted.Done, Said: deleted.Said})
		}
		return response, nil
	})
}

func (s *service) Pending(ctx context.Context, _ *debugv1.PendingRequest) (*debugv1.PendingResponse, error) {
	s.debug.Sweep(ctx)
	return &debugv1.PendingResponse{Links: links(s.debug.Pending())}, nil
}

// links converts debug.Link values to protobuf Link messages.
func links(in []debug.Link) []*debugv1.Link {
	out := make([]*debugv1.Link, len(in))
	for i, link := range in {
		out[i] = &debugv1.Link{Title: link.Title, Address: link.Address, Service: link.Service, Deletes: link.Deletes}
		if !link.Until.IsZero() {
			out[i].Until = timestamppb.New(link.Until)
		}
	}
	return out
}
