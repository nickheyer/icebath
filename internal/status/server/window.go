package server

import (
	"context"
	"errors"
	"sync"

	"connectrpc.com/connect/v2"

	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/status"
	statusv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1"
	"github.com/nickheyer/icebath/v2/pkg/gen/icebath/status/v1/statusv1connect"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// Terminal status sections (shortcuts, notifications, image rendering) only work in the process
// that owns the terminal. A window connected to another process's server keeps a StatusWindowService.Asks
// stream open, and each status report (RPC, dump, or /system) asks it for those sections and merges
// them into the report. Unresponsive or failing windows increment the report's late/broken counters
// so missing sections are never silently dropped.

// windows queries connected windows for their local terminal status sections (status.Windows).
type windows struct {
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

// Asks streams status requests to the calling window until it closes the stream. Headers are sent
// after registration so subsequent report calls include the window's sections.
func (s *service) Asks(ctx context.Context, _ *statusv1.AsksRequest, out statusv1connect.StatusWindowServiceAsksServerStream) error {
	window := server.WindowID(ctx)
	if window == "" {
		return connect.NewError(connect.CodeFailedPrecondition, "Only a terminal window can provide terminal status sections.")
	}
	if !s.windows.hub.Accepts(window, server.RequestStatus) {
		return connect.NewError(connect.CodeFailedPrecondition, "This window did not declare support for status requests.")
	}
	asks, gone, done := s.windows.asks.Open(window)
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

// Answer receives the calling window's response to a single ask.
func (s *service) Answer(ctx context.Context, request *statusv1.AnswerRequest) (*statusv1.AnswerResponse, error) {
	return &statusv1.AnswerResponse{Gone: s.windows.asks.Answer(server.WindowID(ctx), request.GetId(), request)}, nil
}

// Offers declares the status request capability so connected windows know to open an Asks stream.
func (s *service) Offers() server.Offers {
	return server.Offers{Requests: []string{server.RequestStatus}}
}

// Joins reports whether ctx comes from a window with an active Asks stream that handles status requests.
func (w *windows) Joins(ctx context.Context) bool {
	window := server.WindowID(ctx)
	return w != nil && w.hub.Accepts(window, server.RequestStatus) && w.asks.Listening(window)
}

// Sections queries the calling window for its report sections. A window error or a spoofed
// standard section name increments the broken count. If the window closed its stream or stopped
// handling status requests in the meantime, no sections are added.
func (w *windows) Sections(ctx context.Context, cfg *config.Config, depth status.Depth, form status.Form, section string) ([]status.Section, int, int, bool) {
	window := server.WindowID(ctx)
	if !w.hub.Accepts(window, server.RequestStatus) {
		return nil, 0, 0, true
	}
	answer, err := w.asks.Ask(ctx, window,
		func(id string) *statusv1.Ask {
			return &statusv1.Ask{Id: id, Report: &statusv1.ReportRequest{Profile: cfg.Profile(), Depth: depthOf()[depth], Section: section,
				Hidden: form == status.Set}}
		},
		func(id string) *statusv1.Ask { return &statusv1.Ask{Id: id, Ended: true} })
	switch {
	case errors.Is(err, server.ErrNoWindow):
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
		sections = append(sections, status.Section{Name: sent.GetName(), Title: sent.GetTitle(), Order: int(sent.GetOrder()), Window: true,
			Rows: unrows(sent.GetRows())})
	}
	return sections, late, broken, true
}

// unrows converts protobuf rows back into status rows (secrets are already masked by the window).
func unrows(in []*statusv1.Row) []status.Row {
	out := make([]status.Row, len(in))
	named := markOf()
	for i, row := range in {
		out[i] = status.Row{Label: row.GetLabel(), Value: row.GetValue(), Mark: named[row.GetMark()], Notes: row.GetNotes(),
			Rows: unrows(row.GetRows())}
	}
	return out
}

// Window runs the client side of StatusWindowService for a window. Until ctx is cancelled it keeps an Asks stream open over conn
// and answers each ask with sections, which builds the sections only the window can build. A cancelled ask stops at once and is
// not answered. ready is called once the first stream opens or fails for good.
func Window(ctx context.Context, conn *connect.Client,
	sections func(ctx context.Context, request *statusv1.ReportRequest) (*statusv1.AnswerRequest, error), ready func()) {
	client := statusv1connect.NewStatusWindowServiceClient(conn)
	server.Answering(ctx,
		func(ctx context.Context) (statusv1connect.StatusWindowServiceAsksClientStream, error) {
			return client.Asks(ctx, &statusv1.AsksRequest{})
		},
		func(ask *statusv1.Ask) (string, bool) { return ask.GetId(), ask.GetEnded() },
		func(ctx context.Context, ask *statusv1.Ask) {
			out := &statusv1.AnswerRequest{Id: ask.GetId()}
			built, err := sections(ctx, ask.GetReport())
			if built != nil {
				out.Sections, out.Late, out.Broken, out.Error = built.GetSections(), built.GetLate(), built.GetBroken(), built.GetError()
			}
			if err != nil && ctx.Err() == nil && out.Error == "" {
				out.Error = strs.Full(err.Error())
			}
			if ctx.Err() == nil {
				client.Answer(ctx, out)
			}
		}, ready)
}
