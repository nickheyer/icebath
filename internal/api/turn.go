package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	sessionsv1 "github.com/nickheyer/icebath/v2/pkg/gen/icebath/sessions/v1"
	"github.com/nickheyer/icebath/v2/pkg/strs"
)

// asking holds the resolved parameters for starting a single API turn.
type asking struct {
	// Target session ID and optional run/session title.
	session, title string
	// User prompt text, attached images, and extra system instructions.
	text   string
	media  []*sessionsv1.Media
	system string
	// Resolved provider/model route override, if any.
	route modelRoute
	// Reject interactive approval/clarification prompts instead of waiting for user responses.
	unattended bool
	// Record run events for later polling via /v1/runs/{id}/events, and display model name.
	tracked bool
	model   string
	// Buffer only completed messages instead of streaming text/reasoning deltas.
	whole bool
	// Request-level reasoning effort and speed overrides, taking precedence over route defaults.
	tuning tuning
}

// steps buffers runner steps in order for concurrent consumers without blocking the runner.
type steps struct {
	mu     sync.Mutex
	held   []runner.Step
	ended  bool
	signal chan struct{}
}

func newSteps() *steps { return &steps{signal: make(chan struct{}, 1)} }

func (s *steps) wake() {
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

func (s *steps) put(step runner.Step) {
	s.mu.Lock()
	s.held = append(s.held, step)
	s.mu.Unlock()
	s.wake()
}

func (s *steps) end() {
	s.mu.Lock()
	s.ended = true
	s.mu.Unlock()
	s.wake()
}

// next waits up to wait for buffered steps, returning over when the turn has ended and all steps are drained.
func (s *steps) next(ctx context.Context, wait time.Duration) (taken []runner.Step, over bool, err error) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		s.mu.Lock()
		taken, s.held = s.held, nil
		over = s.ended
		s.mu.Unlock()
		if len(taken) > 0 || over {
			return taken, over && len(taken) == 0, nil
		}
		select {
		case <-s.signal:
		case <-timer.C:
			return nil, false, nil
		case <-ctx.Done():
			return nil, false, ctx.Err()
		}
	}
}

// turn tracks an active agent run started by an API request.
type turn struct {
	api   *API
	cfg   *config.Config
	run   *runner.Run
	steps *steps
	// Closed when the runner completion callback fires.
	done chan struct{}
	// Session usage snapshot captured before the turn began.
	before *sessionsv1.Usage
	began  string
	// Tracked run handle for status, events, approvals, steering, and cancellation.
	tracked *tracked
}

// usage holds input and output token totals for an API turn.
type usage struct {
	Input, Output int64
}

// admit acquires a concurrency slot for the profile or returns 429 Too Many Requests if MaxRuns is reached.
func (a *API) admit(cfg *config.Config) (release func(), err error) {
	limit := cfg.GetInt(apiconfig.MaxRuns)
	profile := cfg.Profile()
	a.mu.Lock()
	defer a.mu.Unlock()
	if limit > 0 && a.answering[profile] >= limit {
		return nil, &failure{Status: http.StatusTooManyRequests, Kind: rateLimited, Code: "rate_limit_exceeded",
			Message: fmt.Sprintf("Profile is already handling %d concurrent requests. Try again shortly.", limit),
			Headers: map[string]string{"Retry-After": "1"}}
	}
	a.answering[profile]++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.answering[profile]--
			a.mu.Unlock()
		})
	}, nil
}

// begin dispatches a turn to the runner and returns its handle. The turn runs until completion or explicit stop.
func (a *API) begin(ctx context.Context, cfg *config.Config, ask asking) (*turn, error) {
	release, err := a.admit(cfg)
	if err != nil {
		return nil, err
	}
	t := &turn{api: a, cfg: cfg, steps: newSteps(), done: make(chan struct{}), began: ask.session}
	if store, err := a.runner.Store(cfg); err == nil && ask.session != "" {
		if session, err := store.Get(ctx, ask.session); err == nil {
			t.before = session.GetUsage()
		}
	}
	// Hold step notifications until t.tracked is initialized with the run ID.
	ready := make(chan struct{})
	// Admit the message under the request's API key principal; idempotency deduplication happens before begin.
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Title: ask.title, Session: ask.session, Text: ask.text, Media: ask.media,
		Principal:    authority.PrincipalAPI.With(server.KeyID(ctx)),
		Instructions: ask.system, Provider: ask.route.Provider, Model: ask.route.Model, Effort: strs.Filled(ask.tuning.effort, ask.route.Effort),
		Speed: strs.Filled(ask.tuning.speed, ask.route.Speed), Unattended: ask.unattended, Watch: func(step runner.Step) {
			<-ready
			// Record run state transitions (such as approvals) even for untracked synchronous/streaming calls so /v1/runs/{id}/approval works.
			if t.tracked != nil && !ask.tracked {
				t.tracked.note(step, 0)
			}
			if !ask.whole || step.Message != nil {
				t.steps.put(step)
			}
		}}
	run, err := a.runner.Dispatch(ctx, request, func(*runner.Run) {
		<-ready
		release()
		// Remove ephemeral live tracking on completion; recent runner records handle post-run status lookups.
		if t.tracked != nil && !ask.tracked {
			a.mu.Lock()
			delete(a.live, t.tracked.id)
			a.mu.Unlock()
		}
		t.steps.end()
		close(t.done)
	})
	if err != nil {
		release()
		return nil, err
	}
	t.run = run
	t.tracked = a.track(cfg, t, strs.Filled(ask.model, modelName(cfg)), ask.session, ask.tracked)
	close(ready)
	return t, nil
}

// stop cancels the active run.
func (t *turn) stop() {
	t.api.runner.Cancel(t.cfg.Profile(), t.run.ID)
}

// wait blocks until the run completes, cancelling it if ctx is cancelled first.
func (t *turn) wait(ctx context.Context) runner.Reply {
	select {
	case <-t.done:
	case <-ctx.Done():
		t.stop()
		<-t.done
	}
	return t.run.Reply
}

// thought joins reasoning text from all assistant messages produced during the turn.
func (t *turn) thought() string {
	var thoughts []string
	for {
		taken, over, _ := t.steps.next(context.Background(), 0)
		for _, step := range taken {
			if thought := strings.TrimSpace(step.Message.GetReasoning()); thought != "" && step.Message.GetRole() == sessionsv1.Role_ROLE_ASSISTANT {
				thoughts = append(thoughts, thought)
			}
		}
		if over || len(taken) == 0 {
			return strings.Join(thoughts, "\n\n")
		}
	}
}

// used computes token usage delta for the turn, or total session usage if compaction moved to a new session.
func (t *turn) used(ctx context.Context) usage {
	store, err := t.api.runner.Store(t.cfg)
	if err != nil {
		return usage{}
	}
	session, err := store.Get(ctx, t.run.Reply.Session)
	if err != nil {
		return usage{}
	}
	after := session.GetUsage()
	out := usage{Input: after.GetInput() + after.GetCacheRead() + after.GetCacheWrite(), Output: after.GetOutput() + after.GetReasoning()}
	if t.run.Reply.Session == t.began && t.before != nil {
		out.Input -= t.before.GetInput() + t.before.GetCacheRead() + t.before.GetCacheWrite()
		out.Output -= t.before.GetOutput() + t.before.GetReasoning()
	}
	return usage{Input: max(out.Input, 0), Output: max(out.Output, 0)}
}

// finished maps a runner.Reply to an OpenAI finish_reason and completion flag.
func finished(reply runner.Reply) (reason string, completed bool) {
	switch {
	case reply.Stopped && reply.Failure == "":
		return "cancelled", false
	case reply.Failure != "":
		return "error", false
	}
	return "stop", true
}
