package extensionsdk

import (
	"context"
	"slices"
	"time"

	protocolv1 "github.com/lotekrelay/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// ForkSpec configures a background session fork started via Host.ForkSession.
type ForkSpec struct {
	// Prompt specifies the fork's task (max 8192 characters).
	Prompt string
	// Tools restricts callable tools to extension tools and allowed background tools.
	Tools []string
	// MaxIterations limits model call rounds (default 8, range 1-16).
	MaxIterations int
	// InputBudget limits total input tokens, or zero to use the profile's background review budget.
	InputBudget int64
	// Task specifies a helper task model, or empty to use the session model.
	Task string
	// Timeout limits run duration (default unlimited, max 30m).
	Timeout time.Duration
	// OnTool receives ordered tool call notifications with secrets masked until the fork ends.
	OnTool func(ctx context.Context, tool, arguments string)
}

// Forked describes the state and result of a session fork.
type Forked struct {
	ID      string
	Outcome string
	Result  string
	Actions []string
}

// Session fork states and terminal outcomes.
const (
	ForkDeferred   = "deferred"
	ForkRunning    = "running"
	ForkOK         = "ok"
	ForkCancelled  = "cancelled"
	ForkSuperseded = "superseded"
	ForkTimeout    = "timeout"
	ForkBudget     = "budget_exhausted"
	ForkError      = "error"
	ForkRefused    = "refused"
)

// Done reports whether the fork has reached a terminal state.
func (f Forked) Done() bool {
	return f.Outcome != ForkDeferred && f.Outcome != ForkRunning
}

func forked(f *protocolv1.Fork) Forked {
	return Forked{ID: f.GetId(), Outcome: f.GetOutcome(), Result: f.GetResult(), Actions: f.GetActions()}
}

func (h *host) ForkSession(ctx context.Context, sessionID string, spec ForkSpec) (Forked, error) {
	request := &protocolv1.SessionFork{Session: sessionID, Prompt: spec.Prompt, Tools: spec.Tools, MaxIterations: count(spec.MaxIterations),
		InputBudget: max(spec.InputBudget, 0), Task: spec.Task, TimeoutSeconds: max(spec.Timeout, 0).Seconds()}
	if spec.OnTool == nil {
		var out protocolv1.Fork
		if err := h.request(ctx, request, &out); err != nil {
			return Forked{}, err
		}
		return forked(&out), nil
	}
	p := h.peer
	p.mu.Lock()
	p.forking++
	p.mu.Unlock()
	var out protocolv1.Fork
	err := h.request(ctx, request, &out)
	f := forked(&out)
	// Drain any tool notifications that arrived before the SessionFork RPC returned.
	for {
		p.mu.Lock()
		var early []*protocolv1.ForkTool
		if err == nil {
			p.early = slices.DeleteFunc(p.early, func(notice *protocolv1.ForkTool) bool {
				if notice.GetFork() == f.ID {
					early = append(early, notice)
					return true
				}
				return false
			})
		}
		if len(early) == 0 {
			if err == nil && !f.Done() {
				if p.forks == nil {
					p.forks = map[string]func(context.Context, string, string){}
				}
				p.forks[f.ID] = spec.OnTool
			}
			if p.forking--; p.forking == 0 {
				p.early = nil
			}
			p.mu.Unlock()
			break
		}
		p.mu.Unlock()
		for _, notice := range early {
			spec.OnTool(ctx, notice.GetTool(), notice.GetArguments())
		}
	}
	if err != nil {
		return Forked{}, err
	}
	return f, nil
}

func (h *host) ForkStatus(ctx context.Context, id string) (Forked, error) {
	var out protocolv1.Fork
	return h.peer.settled(id, &out, h.request(ctx, &protocolv1.ForkLook{Id: id}, &out))
}

func (h *host) AwaitFork(ctx context.Context, id string, timeout time.Duration) (Forked, error) {
	var out protocolv1.Fork
	return h.peer.settled(id, &out, h.request(ctx, &protocolv1.ForkWait{Id: id, TimeoutSeconds: max(timeout, 0).Seconds()}, &out))
}

func (h *host) CancelFork(ctx context.Context, id string) (Forked, error) {
	var out protocolv1.Fork
	return h.peer.settled(id, &out, h.request(ctx, &protocolv1.ForkCancel{Id: id}, &out))
}

func (p *peer) settled(id string, out *protocolv1.Fork, err error) (Forked, error) {
	if err != nil {
		if Unknown(err) {
			p.forget(id)
		}
		return Forked{}, err
	}
	f := forked(out)
	if f.Done() {
		p.forget(f.ID)
	}
	return f, nil
}

func (p *peer) forget(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.forks, id)
}

func (p *peer) forkTool(ctx context.Context, notice *protocolv1.ForkTool) {
	p.mu.Lock()
	heard := p.forks[notice.GetFork()]
	if heard == nil && p.forking > 0 {
		p.early = append(p.early, notice)
	}
	p.mu.Unlock()
	if heard != nil {
		heard(ctx, notice.GetTool(), notice.GetArguments())
	}
}
