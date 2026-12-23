package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/rs/zerolog/log"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentconfig "github.com/lotekrelay/icebath/v2/internal/plugins/defaults/agents/agent/config"
	"github.com/lotekrelay/icebath/v2/internal/sessions"
	agentv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/plugins/agent/v1"
	sessionsv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/sessions/v1"
)

// Control actions on the goal. Every other action names an automation as "<kind>.<action>".
const (
	controlGoalPause     = "goal.pause"
	controlGoalResume    = "goal.resume"
	controlGoalClear     = "goal.clear"
	controlGoalUnwait    = "goal.unwait"
	controlSubgoalAdd    = "subgoal.add"
	controlSubgoalRemove = "subgoal.remove"
	controlSubgoalClear  = "subgoal.clear"
)

// Wait barrier types of a parked goal.
const (
	barrierUntil   = "until"
	barrierProcess = "process"
)

// waitBarrier describes what a parked goal waits on as an absolute condition, leaving any countdown to the client. A pause whose
// time has passed is no longer a barrier, even before the goal wakes from it.
func waitBarrier(g *goalState) *agentv1.WaitBarrier {
	if g == nil || g.Status != agentconfig.GoalActive || !g.parked() {
		return nil
	}
	switch {
	case g.WaitProcess != "":
		return &agentv1.WaitBarrier{Type: barrierProcess, Target: g.WaitProcess, Reason: g.WaitReason}
	case g.WaitPID != 0:
		return &agentv1.WaitBarrier{Type: barrierProcess, Target: strconv.Itoa(g.WaitPID), Reason: g.WaitReason}
	case time.Now().Before(g.WaitUntil):
		return &agentv1.WaitBarrier{Type: barrierUntil, Until: timestamppb.New(g.WaitUntil), Reason: g.WaitReason}
	}
	return nil
}

// automationProto converts an automation a sessions registrant keeps into its wire form.
func automationProto(kept sessions.Automation) *agentv1.Automation {
	out := &agentv1.Automation{Kind: kept.Kind, Prompt: kept.Prompt, Status: kept.Status, Cadence: kept.Cadence,
		IntervalSeconds: kept.Interval.Seconds(), Runs: int32(kept.Runs), Times: int32(kept.Times), Until: kept.Until, Reason: kept.Reason,
		Running: kept.Running, DeferredByGoal: kept.Deferred, Actions: kept.Actions, Mode: kept.Mode, DelaySeconds: kept.Delay.Seconds(),
		Budget: kept.Budget, Quiet: kept.Quiet}
	if !kept.Created.IsZero() {
		out.Created = timestamppb.New(kept.Created)
	}
	if !kept.Last.IsZero() {
		out.Last = timestamppb.New(kept.Last)
	}
	if !kept.Next.IsZero() {
		out.Next = timestamppb.New(kept.Next)
	}
	return out
}

// Controls returns the goal and automations of a session as one snapshot. The revision is a hash of the visible state, so two reads
// of an unchanged session carry the same revision, and it is empty when the session carries nothing. The update time comes only
// from stored timestamps, so a read never makes one up.
func (a *Agent) Controls(ctx context.Context, id string) (*agentv1.SessionControl, error) {
	store, err := a.store()
	if err != nil {
		return nil, err
	}
	session, err := atTip(ctx, store, id, func(tip string) (*sessionsv1.Session, error) { return store.Get(ctx, tip) })
	if err != nil {
		return nil, err
	}
	control := &agentv1.SessionControl{}
	var updated time.Time
	if g := goalOf(session); g.held() {
		control.Goal, control.Wait = goalProto(session, g), waitBarrier(g)
		updated = laterOf(g.Created, g.LastTurn)
	}
	kept, err := a.sessions.Automations(ctx, a.config.In(session.GetProfile()), session.GetId())
	if err != nil {
		return nil, err
	}
	for _, automation := range kept {
		control.Automations = append(control.Automations, automationProto(automation))
		updated = laterOf(updated, laterOf(automation.Created, automation.Last))
	}
	if control.GetGoal() == nil && len(control.GetAutomations()) == 0 {
		return control, nil
	}
	canonical, err := proto.MarshalOptions{Deterministic: true}.Marshal(control)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	control.Revision = hex.EncodeToString(sum[:])
	if !updated.IsZero() {
		control.Updated = timestamppb.New(updated)
	}
	return control, nil
}

// controlled sends the session's control snapshot to the watchers of r when its revision differs from the last one sent. The read,
// the comparison, and the send happen under one hold of r.controlling, so a snapshot read before a change is never sent after the
// snapshot that follows it.
func (a *Agent) controlled(r *run) {
	r.controlling.Lock()
	defer r.controlling.Unlock()
	control, err := a.Controls(a.ctx, r.sessionID())
	if err != nil {
		log.Debug().Str("session", r.sessionID()).Err(err).Msg("Could not read session controls to publish them")
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if control.GetRevision() == r.controlAt {
		return
	}
	r.controlAt = control.GetRevision()
	r.publish(&agentv1.WatchResponse{Event: &agentv1.WatchResponse_Control{Control: control}})
}

// automated publishes the controls of a session whose automations changed, when the session is active here.
func (a *Agent) automated(session string) {
	if r := a.here(session); r != nil {
		a.aside(func() { a.controlled(r) })
	}
}

// controlRequest is one validated control action.
type controlRequest struct {
	action string
	// Subgoal text for controlSubgoalAdd, and the 1-based position for controlSubgoalRemove.
	text  string
	index int
	// Revision the caller last saw, or empty to act on whatever is current.
	expected string
}

// checked validates the action and its arguments before anything is read or changed.
func (c controlRequest) checked() (controlRequest, error) {
	c.action = strings.ToLower(strings.TrimSpace(c.action))
	kind, verb, found := strings.Cut(c.action, ".")
	switch {
	case c.action == "":
		return c, connect.NewError(connect.CodeInvalidArgument, "Name the control action to apply, such as goal.pause.")
	case strings.HasPrefix(c.action, "goal.gate"), kind == "gate":
		return c, connect.NewError(connect.CodeInvalidArgument, "Gate actions are not available as control actions. Use the gate commands of the goal.")
	case !found || kind == "" || verb == "":
		return c, connect.NewError(connect.CodeInvalidArgument, "The control action "+c.action+" is not known.")
	}
	switch c.action {
	case controlSubgoalAdd:
		if c.text = strings.TrimSpace(c.text); c.text == "" {
			return c, connect.NewError(connect.CodeInvalidArgument, "Give the text of the subgoal to add.")
		}
	case controlSubgoalRemove:
		if c.index < 1 {
			return c, connect.NewError(connect.CodeInvalidArgument, "Give the position of the subgoal to remove, counting from 1.")
		}
	}
	return c, nil
}

// Control applies one control action to a session and returns the snapshot that results with the text confirming the action. Goal and
// subgoal actions run the same verbs as the goal commands. Any other action is handed to the registrant that keeps that automation.
// A caller that names the revision it last saw is refused when the controls changed since, so it never acts on a stale snapshot.
func (a *Agent) Control(ctx context.Context, id string, request controlRequest) (*agentv1.SessionControl, string, error) {
	request, err := request.checked()
	if err != nil {
		return nil, "", err
	}
	if request.expected != "" {
		current, err := a.Controls(ctx, id)
		if err != nil {
			return nil, "", err
		}
		if current.GetRevision() != request.expected {
			return nil, "", connect.NewError(connect.CodeAborted, "The session's controls changed since they were read. Read them again, then retry.")
		}
	}
	var said string
	switch request.action {
	case controlGoalPause:
		said, _, err = a.PauseGoal(ctx, id)
	case controlGoalResume:
		said, _, err = a.ResumeGoal(ctx, id)
	case controlGoalClear:
		said, err = a.ClearGoal(ctx, id)
	case controlGoalUnwait:
		said, _, err = a.UnwaitGoal(ctx, id)
	case controlSubgoalAdd:
		said, _, err = a.AddSubgoal(ctx, id, request.text)
	case controlSubgoalRemove:
		said, _, err = a.RemoveSubgoal(ctx, id, request.index)
	case controlSubgoalClear:
		said, _, err = a.ClearSubgoals(ctx, id)
	default:
		said, err = a.automate(ctx, id, request.action)
	}
	if err != nil {
		return nil, "", err
	}
	control, err := a.Controls(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if r := a.serving(ctx, id); r != nil {
		a.controlled(r)
	}
	return control, said, nil
}

// automate applies an "<kind>.<action>" control action to an automation of the session.
func (a *Agent) automate(ctx context.Context, id, action string) (string, error) {
	store, err := a.store()
	if err != nil {
		return "", err
	}
	session, err := atTip(ctx, store, id, func(tip string) (*sessionsv1.Session, error) { return store.Get(ctx, tip) })
	if err != nil {
		return "", err
	}
	kind, verb, _ := strings.Cut(action, ".")
	said, err := a.sessions.Automate(ctx, a.config.In(session.GetProfile()), session.GetId(), kind, verb)
	if errors.Is(err, sessions.ErrNoAutomation) {
		return "", connect.NewError(connect.CodeInvalidArgument, "The control action "+action+" is not known.")
	}
	return said, err
}

func (s *service) Controls(ctx context.Context, request *agentv1.ControlsRequest) (*agentv1.ControlsResponse, error) {
	id, err := s.agent.scopedTip(ctx, request.GetProfile(), request.GetSessionId())
	if err != nil {
		return nil, err
	}
	control, err := s.agent.Controls(ctx, id)
	if err != nil {
		return nil, err
	}
	return &agentv1.ControlsResponse{Control: control}, nil
}

// Control applies one control action to the session, once per request ID.
func (s *service) Control(ctx context.Context, request *agentv1.ControlRequest) (*agentv1.ControlResponse, error) {
	asked := controlRequest{action: request.GetAction(), text: request.GetText(), index: int(request.GetIndex()),
		expected: request.GetExpectedRevision()}
	// Refuse a malformed action before the session is claimed for it.
	if _, err := asked.checked(); err != nil {
		return nil, err
	}
	return once(ctx, s.agent, &s.keyed.control, request.GetProfile(), request.GetRequestId(), []string{request.GetSessionId()},
		func(ctx context.Context) (*agentv1.ControlResponse, error) {
			r, err := s.agent.gate(ctx, request.GetProfile(), request.GetSessionId())
			if err != nil {
				return nil, err
			}
			control, said, err := s.agent.Control(ctx, r.sessionID(), asked)
			if err != nil {
				return nil, refusal(err)
			}
			return &agentv1.ControlResponse{Control: control, Said: said}, nil
		})
}
