package server

import (
	"context"
	"maps"
	"slices"
	"strings"

	"connectrpc.com/connect/v2"

	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	"github.com/lotekrelay/icebath/v2/pkg/pasted"
	"github.com/lotekrelay/icebath/v2/pkg/strs"
)

// Kinds of side work a session asks for: a side question (/btw) and a background task (/bg). Neither is a turn of the session, and
// nothing of either is added to its conversation.
const (
	sideBtw        = "btw"
	sideBackground = "background"
)

// Side work each costs model calls, so a session has at most sidesMost of each kind under way and a profile sidesProfileMost in all.
const (
	sidesMost        = 4
	sidesProfileMost = 16
)

// takeSide counts one more piece of side work of kind for r, or refuses it when the session or its profile already has as much under
// way as it may. A background task counts until its run ends (background.go), a side question until sideDone.
func (a *Agent) takeSide(r *run, kind string) error {
	profile, load := r.profileName(), 0
	for _, other := range a.held() {
		if other == r || other.profileName() != profile {
			continue
		}
		other.mu.Lock()
		load += other.asking + other.background
		other.mu.Unlock()
	}
	r.mu.Lock()
	own := r.background
	if kind == sideBtw {
		own = r.asking
	}
	switch {
	case own >= sidesMost && kind == sideBtw:
		r.mu.Unlock()
		return connect.NewError(connect.CodeResourceExhausted, "This session already has "+strs.Count(sidesMost, "side question")+
			" being answered. Wait for one of the answers, then ask again.")
	case own >= sidesMost:
		r.mu.Unlock()
		return connect.NewError(connect.CodeResourceExhausted, "This session already has "+strs.Count(sidesMost, "background task")+
			" running. Wait for one to finish, then start another.")
	case load+r.asking+r.background >= sidesProfileMost:
		r.mu.Unlock()
		return connect.NewError(connect.CodeResourceExhausted, "The profile "+profile+" already has "+strs.Number(sidesProfileMost)+
			" side questions and background tasks under way. Wait for some to finish, then try again.")
	}
	if kind == sideBtw {
		r.asking++
	} else {
		r.background++
	}
	r.mu.Unlock()
	if kind != sideBtw {
		a.changed(r)
	}
	return nil
}

// sideDone counts a side question of r as answered and writes the session's pending end if it only waited for that answer.
func (a *Agent) sideDone(r *run) {
	r.mu.Lock()
	r.asking = max(r.asking-1, 0)
	r.mu.Unlock()
	a.settleRun(r)
}

// sideTaskID returns a fresh ID for a side question of the given kind.
func sideTaskID(kind string) string {
	return kind + "_" + strings.ToLower(strs.Random(8))
}

// sided sends the answer of side work to the watchers of r as a side event, kept in the session's event sequence so a client that
// reconnects receives it again, and notes it in the session as the answer of the command line that asked for it when line is not
// empty.
func (a *Agent) sided(r *run, result *agentv1.SideResult, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Side{Side: result}})
	if line != "" {
		a.answered(r, line, result.GetText(), result.GetFailed())
	}
}

// frozen returns copies of the session's own settings (its launch choices over the baseline it started with) and of its loaded
// skills, which work done for the session away from its turns runs under.
func (r *run) frozen() (map[string]any, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var settings map[string]any
	if layer := r.overrides.Layer(); layer != nil && len(layer.Values) > 0 {
		settings = maps.Clone(layer.Values)
	}
	return settings, slices.Clone(r.skills)
}

// Btw asks a side question about the session for a client that may write to it, and answers at once with the task ID the answer
// carries when it arrives. A request sent again with the same request ID gets the first task ID and asks nothing twice.
func (s *service) Btw(ctx context.Context, request *agentv1.BtwRequest) (*agentv1.BtwResponse, error) {
	text := strings.TrimSpace(pasted.Sanitize(request.GetText()))
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Type the side question to ask, such as which file was that?")
	}
	return once(ctx, s.agent, &s.keyed.btw, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.BtwResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			_, task, err := s.agent.askSide(ctx, r.sessionID(), text)
			switch {
			case err != nil && s.agent.ctx.Err() != nil:
				return nil, connect.NewError(connect.CodeUnavailable, err.Error())
			case err != nil:
				return nil, err
			}
			return &agentv1.BtwResponse{TaskId: task}, nil
		})
}

// Background starts a background task of the session for a client that may write to it, and answers at once with the task's ID. A
// request sent again with the same request ID gets the first task ID and starts nothing twice.
func (s *service) Background(ctx context.Context, request *agentv1.BackgroundRequest) (*agentv1.BackgroundResponse, error) {
	text := strings.TrimSpace(pasted.Sanitize(request.GetText()))
	if text == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, "Type what the background task should do, such as run the tests and fix "+
			"what fails.")
	}
	return once(ctx, s.agent, &s.keyed.background, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.BackgroundResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			_, task, err := s.agent.startBackground(ctx, r.sessionID(), text)
			if err != nil {
				return nil, err
			}
			return &agentv1.BackgroundResponse{TaskId: task}, nil
		})
}
