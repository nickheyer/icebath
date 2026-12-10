package extensionsdk

import (
	"context"
	"slices"
	"time"

	protocolv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/extensions/protocol/v1"
)

// What a fork of a session is to do
type ForkSpec struct {
	// What the fork's agent is to do, 8192 characters at most
	Prompt string
	// Tools it may call, of those the extension registered and those the user grants it under Background run tools. Any other call is denied
	Tools []string
	// Rounds of model calls, 8 when zero, from 1 to 16
	MaxIterations int
	// Input tokens it may send in all, at most the bound the user sets for background reviews, which applies when zero
	InputBudget int64
	// Helper task of the extension whose model runs the fork, the session's own model when empty
	Task string
	// Longest it may run, no limit when zero and 30 minutes at most
	Timeout time.Duration
	// Hears each call the fork makes of a tool it may call, in order as the calls start: the tool and its arguments as JSON with secrets
	// masked. It is let go of once ForkStatus, AwaitFork or CancelFork gives the fork as ended. nil hears none
	OnTool func(ctx context.Context, tool, arguments string)
}

// A fork of a session the extension started, as it stands
type Forked struct {
	// Its id, which ForkStatus, AwaitFork and CancelFork take
	ID string
	// One of the Fork outcomes, ForkRefused or ForkError with a colon and the reason after it
	Outcome string
	// Its final text, empty until it ended with one
	Result string
	// Tools it called, of those it may call, in order
	Actions []string
}

// How a fork stands: waiting for its session to go quiet, running, then how it ended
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

// Whether the fork ended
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
	// The fork may call a tool before its start is answered: the notices kept meanwhile are heard first, in order, then the hearer is kept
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

// The fork as icebath answered it, what hears its calls let go of once it ended or icebath knows no fork of the id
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

// Hands icebath's notice of a fork's call of a tool to what the fork was started with, nothing when it was started with nothing. A notice of
// a fork not known while a fork that hears its calls is being started is kept for that start, which may be its own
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
