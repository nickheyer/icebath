package server

import (
	"context"
	"errors"
	"sync"
	"time"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/lotekrelay/icebath/v2/internal/config"
	"github.com/lotekrelay/icebath/v2/internal/server"
	"github.com/lotekrelay/icebath/v2/internal/status"
	statusv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/lotekrelay/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
)

// Some status sections only a client program can build: its version, its permissions, its rendering and its connection. A client
// keeps a StatusClientService.Asks stream open, and each status report served for its window (Report, Dump or /system) asks it for
// those sections and merges them into the report. A client that does not answer or fails adds to the report's late and broken
// counts, so its sections never go missing without a word.

// clients asks the client programs of connected windows for their own status sections (status.Clients).
type clients struct {
	hub  *server.Windows
	asks server.Asks[*statusv1.Ask, *statusv1.AnswerRequest]
}

// depthOf maps report depths to protobuf values (the reverse of depths).
var depthOf = sync.OnceValue(func() map[status.Depth]statusv1.Depth {
	return map[status.Depth]statusv1.Depth{status.Brief: statusv1.Depth_DEPTH_UNSPECIFIED, status.Full: statusv1.Depth_DEPTH_FULL,
		status.Deep: statusv1.Depth_DEPTH_DEEP}
})

// markOf maps protobuf row marks to status marks (the reverse of marks).
var markOf = sync.OnceValue(func() map[statusv1.Mark]status.Mark {
	return map[statusv1.Mark]status.Mark{statusv1.Mark_MARK_UNSPECIFIED: status.Plain, statusv1.Mark_MARK_GOOD: status.Good,
		statusv1.Mark_MARK_OFF: status.Off, statusv1.Mark_MARK_WARN: status.Warn, statusv1.Mark_MARK_BAD: status.Bad}
})

// Asks streams status requests to the calling client until it closes the stream. Headers are sent after registration, so the report
// calls that follow include the client's sections.
func (s *service) Asks(ctx context.Context, _ *statusv1.AsksRequest, out statusv1connect.StatusClientServiceAsksServerStream) error {
	window := server.WindowID(ctx)
	if window == "" {
		return connect.NewError(connect.CodeFailedPrecondition, "Only a client that identifies itself can provide its own status sections.")
	}
	if !s.clients.hub.Accepts(window, server.RequestStatus) {
		return connect.NewError(connect.CodeFailedPrecondition, "This client did not declare support for status requests.")
	}
	asks, gone, done := s.clients.asks.Open(window)
	defer done()
	if err := out.SendHeaders(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-gone:
			return nil
		case ask := <-asks:
			if err := out.Send(ask); err != nil {
				return err
			}
		}
	}
}

// Answer receives the calling client's answer to one ask.
func (s *service) Answer(ctx context.Context, request *statusv1.AnswerRequest) (*statusv1.AnswerResponse, error) {
	window := server.WindowID(ctx)
	return s.answered.Once(ctx, window+"\x00"+request.GetId(), request.GetRequestId(), func() (*statusv1.AnswerResponse, error) {
		return &statusv1.AnswerResponse{Gone: s.clients.asks.Answer(window, request.GetId(), request)}, nil
	})
}

// Offers declares the status request kind, so the clients of connected windows know to open an Asks stream.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestStatus}}
}

// Joins reports whether ctx comes from a window with a client that keeps an Asks stream open and handles status requests.
func (c *clients) Joins(ctx context.Context) bool {
	window := server.WindowID(ctx)
	return c != nil && c.hub.Accepts(window, server.RequestStatus) && c.asks.Listening(window)
}

// Sections asks the calling client for its report sections, telling it how long the report still waits. A client error or a section
// named like a standard section counts as broken. A client that closed its stream or stopped handling status requests in the
// meantime adds no sections.
func (c *clients) Sections(ctx context.Context, cfg *config.Config, depth status.Depth, form status.Form,
	section string) ([]status.Section, int, int, bool) {
	window := server.WindowID(ctx)
	if !c.hub.Accepts(window, server.RequestStatus) {
		return nil, 0, 0, true
	}
	var limit *durationpb.Duration
	if deadline, ok := ctx.Deadline(); ok {
		limit = durationpb.New(max(time.Until(deadline), 0))
	}
	answer, err := c.asks.Ask(ctx, window,
		func(id string) *statusv1.Ask {
			return &statusv1.Ask{Id: id, Report: &statusv1.ReportRequest{Profile: cfg.Profile(), Depth: depthOf()[depth], Section: section,
				Hidden: form == status.Set}, Limit: limit}
		},
		func(id string) *statusv1.Ask { return &statusv1.Ask{Id: id, Ended: true} })
	switch {
	case errors.Is(err, server.ErrNoClient):
		return nil, 0, 0, true
	case err != nil:
		return nil, 0, 0, false
	}
	late, broken := int(max(answer.GetLate(), 0)), int(max(answer.GetBroken(), 0))
	if answer.GetError() != "" {
		return nil, late, broken + 1, true
	}
	var sections []status.Section
	for _, sent := range answer.GetSections() {
		if sent.GetName() == "" || status.Standard(sent.GetName()) {
			broken++
			continue
		}
		sections = append(sections, status.Section{Name: sent.GetName(), Title: sent.GetTitle(), Order: int(sent.GetOrder()), Client: true,
			Rows: unrows(sent.GetRows())})
	}
	return sections, late, broken, true
}

// unrows converts protobuf rows back into status rows. The client masked its own secrets already.
func unrows(in []*statusv1.Row) []status.Row {
	out := make([]status.Row, len(in))
	named := markOf()
	for i, row := range in {
		out[i] = status.Row{Label: row.GetLabel(), Value: row.GetValue(), Mark: named[row.GetMark()], Notes: row.GetNotes(),
			Rows: unrows(row.GetRows())}
	}
	return out
}
