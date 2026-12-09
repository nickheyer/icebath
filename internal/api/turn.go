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

// What one request asks of the agent
type asking struct {
	// Session it goes on in, and what the run and the session are called
	session, title string
	// What the agent is sent, the images it is shown, and what it is told on top of what every session is told
	text   string
	media  []*sessionsv1.Media
	system string
	// The model that answers, when the request names one of the profile's own
	route modelRoute
	// Nobody answers the prompts of the reply, so one that stops to ask fails
	unattended bool
	// What it does is kept for programs that read it later, as for a run a program started and left. And the model it is told under
	tracked bool
	model   string
	// The answer is handed over whole once it ended, so of what the agent does on the way only the messages it wrote are kept
	whole bool
	// What the request asks of the model beside which model answers, which counts over what the name of the model stands for
	tuning tuning
}

// What the session did while a request was answered, in order, for what reads it as it happens. It never holds the writer up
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

// The next steps, waiting for some at most as long as given: none with over false when the wait passed, over once the answer ended and
// every step was read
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

// A request the agent is answering
type turn struct {
	api   *API
	cfg   *config.Config
	run   *runner.Run
	steps *steps
	// Closed once the answer ended
	done chan struct{}
	// What the session had used of its model before the answer
	before *sessionsv1.Usage
	began  string
	// The run as programs ask about it, answer its prompts, steer and stop it
	tracked *tracked
}

// What the model was sent and wrote for one answer
type usage struct {
	Input, Output int64
}

// Takes a place among the requests the profile answers at once, refused when all are taken
func (a *API) admit(cfg *config.Config) (release func(), err error) {
	limit := cfg.GetInt(apiconfig.MaxRuns)
	profile := cfg.Profile()
	a.mu.Lock()
	defer a.mu.Unlock()
	if limit > 0 && a.answering[profile] >= limit {
		return nil, &failure{Status: http.StatusTooManyRequests, Kind: rateLimited, Code: "rate_limit_exceeded",
			Message: fmt.Sprintf("The profile answers %d requests at once already. Ask again shortly.", limit),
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

// Has the agent answer the request in its session, as a run of the profile. The answer goes on whether the program keeps listening
// or not, until it ends or is stopped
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
	// What the session does reaches what follows the run only once the run is known by its id
	ready := make(chan struct{})
	// The message is admitted for the API client by the id of the key the request came with, on every route that starts a turn. A request
	// sent again under its idempotency key is folded onto the first before a run starts, so each run is an input of its own
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Title: ask.title, Session: ask.session, Text: ask.text, Media: ask.media,
		Principal:    authority.PrincipalAPI.With(server.KeyID(ctx)),
		Instructions: ask.system, Provider: ask.route.Provider, Model: ask.route.Model, Effort: strs.Filled(ask.tuning.effort, ask.route.Effort),
		Speed: strs.Filled(ask.tuning.speed, ask.route.Speed), Unattended: ask.unattended, Watch: func(step runner.Step) {
			<-ready
			// A run nobody reads the events of still knows the prompts it waits on, which a program answers by the id of the run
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
		// A run nobody reads the events of is followed no longer once it ended: what the profile keeps of its runs tells of it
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

// Stops the answer, such as when the program that asked for it is gone
func (t *turn) stop() {
	t.api.runner.Cancel(t.cfg.Profile(), t.run.ID)
}

// Waits for the answer to end, stopping it when the context ends first
func (t *turn) wait(ctx context.Context) runner.Reply {
	select {
	case <-t.done:
	case <-ctx.Done():
		t.stop()
		<-t.done
	}
	return t.run.Reply
}

// What the agent reasoned on the way to an answer that ended, as the messages it wrote keep it, one thought after another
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

// What the answer used of its model: what the session used since before it, or all the session it ended in used when a compression
// moved it on to another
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

// How an answer ended, as an OpenAI client names it, with whether it ran to its end
func finished(reply runner.Reply) (reason string, completed bool) {
	switch {
	case reply.Stopped && reply.Failure == "":
		return "cancelled", false
	case reply.Failure != "":
		return "error", false
	}
	return "stop", true
}
