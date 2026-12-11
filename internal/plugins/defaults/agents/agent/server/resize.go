package server

import (
	"context"
	"strconv"

	agentv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
)

// Resize records the terminal size of the client holding the session. Values below 1 keep the size already recorded. Commands the
// server runs for the user in this session format their output for the recorded size.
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

// withSize adds the recorded terminal size of r to the environment of a command run for the user, under the names programs read it
// from.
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
	columns, rows := s.agent.Resize(r, int(request.GetColumns()), int(request.GetRows()))
	return &agentv1.ResizeResponse{Columns: int32(columns), Rows: int32(rows)}, nil
}
