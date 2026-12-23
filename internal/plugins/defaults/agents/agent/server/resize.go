package server

import (
	"context"
	"strconv"

	"connectrpc.com/connect/v2"

	"github.com/lotekrelay/icebath/v2/internal/server"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Resize records the size, in columns and rows, of the window holding the session. Values below 1 keep the size already recorded.
// Commands the server runs for the user in this session format their output for the recorded size.
func (a *Agent) Resize(r *run, columns, rows int) (int, int) {
	r.mu.Lock()
	changed := false
	if columns > 0 && columns != r.columns {
		r.columns, changed = columns, true
	}
	if rows > 0 && rows != r.rows {
		r.rows, changed = rows, true
	}
	columns, rows = r.columns, r.rows
	r.mu.Unlock()
	if changed {
		a.changed(r)
	}
	return columns, rows
}

// sizedBy reports whether window may report the size of r: the window holding it, or any caller while no window holds it.
func (r *run) sizedBy(window string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.holder == "" || r.holder == window
}

// withSize adds the recorded size of r to the environment of a command run for the user, under the names programs read it from.
func (r *run) withSize(vars map[string]string) map[string]string {
	r.mu.Lock()
	columns, rows := r.columns, r.rows
	r.mu.Unlock()
	if columns <= 0 && rows <= 0 {
		return vars
	}
	if vars == nil {
		vars = map[string]string{}
	}
	if columns > 0 {
		vars["COLUMNS"] = strconv.Itoa(columns)
	}
	if rows > 0 {
		vars["LINES"] = strconv.Itoa(rows)
	}
	return vars
}

func (s *service) Resize(ctx context.Context, request *agentv1.ResizeRequest) (*agentv1.ResizeResponse, error) {
	r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	// Only the window holding the session reports the size the session's commands format their output for. A window that writes
	// beside the holder draws the session at a size of its own, so its report would replace the holder's, which the holder never
	// reports again while its own size stands.
	if !r.sizedBy(server.WindowID(ctx)) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, "Only the window that holds this session reports its size.")
	}
	columns, rows := s.agent.Resize(r, int(request.GetColumns()), int(request.GetRows()))
	return &agentv1.ResizeResponse{Columns: int32(columns), Rows: int32(rows)}, nil
}
