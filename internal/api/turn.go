package api

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cast"

	apiconfig "github.com/nickheyer/icebath/v2/internal/api/config"
	"github.com/nickheyer/icebath/v2/internal/config"
	"github.com/nickheyer/icebath/v2/internal/runner"
	"github.com/nickheyer/icebath/v2/internal/server"
	"github.com/nickheyer/icebath/v2/internal/sessions/authority"
	"github.com/nickheyer/icebath/v2/internal/tools"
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
	// Sender the request names in its author field, labelling the turn for memory, or zero.
	author tools.Author
	// Origin marks runs started through /v1/runs, so recovery can tell them from requests whose caller waits on the connection.
	origin string
	// Pinned keeps a session locked to a model on that model: a failing model fails the turn instead of falling back to the profile's
	// fallback models.
	pinned bool
}

// runsOrigin marks runs started through /v1/runs.
const runsOrigin = "runs"

// authorOf parses the optional author object of a request body into the sender that labels the turn.
func authorOf(raw json.RawMessage) (tools.Author, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return tools.Author{}, nil
	}
	var body struct {
		ID     any `json:"id"`
		Name   any `json:"name"`
		Bot    any `json:"is_bot"`
		Hops   any `json:"hops"`
		Origin any `json:"origin"`
	}
	if json.Unmarshal(raw, &body) != nil {
		return tools.Author{}, &failure{Status: http.StatusBadRequest, Kind: invalidRequest, Code: "invalid_author", Param: "author",
			Message: "author must be an object with id, name or is_bot fields."}
	}
	hops, _ := body.Hops.(float64)
	if hops != math.Trunc(hops) {
		hops = 0
	}
	author, _ := tools.CleanAuthor(cast.ToString(body.ID), cast.ToString(body.Name), Flag(body.Bot, false), int(hops), cast.ToString(body.Origin))
	return author, nil
}

// ownerScope names the caller that owns runs started with ctx: the profile and the API key that authenticated the request, hashed so
// no credential is stored.
func ownerScope(cfg *config.Config, ctx context.Context) string {
	sum := sha256.Sum256([]byte(cfg.Profile() + "\x00" + server.KeyID(ctx)))
	return hex.EncodeToString(sum[:16])
}

// draining refuses new agent work while the server shuts down, so clients retry against the next process.
func draining() *failure {
	return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "gateway_draining",
		Message: "The server is shutting down and takes no new requests. Retry shortly.", Headers: map[string]string{"Retry-After": "1"}}
}

// pausedProfile refuses new agent work while Emergency Stop holds the profile.
func pausedProfile(why string) *failure {
	return &failure{Status: http.StatusServiceUnavailable, Kind: serverError, Code: "profile_paused", Message: why}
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

// drain takes every buffered step without waiting.
func (s *steps) drain() []runner.Step {
	s.mu.Lock()
	defer s.mu.Unlock()
	taken := s.held
	s.held = nil
	return taken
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

// full returns 429 Too Many Requests when the profile already answers MaxRuns requests, or nil. Caller must hold a.mu.
func (a *API) full(cfg *config.Config) *failure {
	if limit := cfg.GetInt(apiconfig.MaxRuns); limit > 0 && a.answering[cfg.Profile()] >= limit {
		return &failure{Status: http.StatusTooManyRequests, Kind: rateLimited, Code: "rate_limit_exceeded",
			Message: fmt.Sprintf("Profile is already handling %d concurrent requests. Try again shortly.", limit),
			Headers: map[string]string{"Retry-After": "1"}}
	}
	return nil
}

// refusing returns why the profile takes no new agent work now: the server is shutting down or the profile is at MaxRuns. It reserves
// nothing.
func (a *API) refusing(cfg *config.Config) error {
	if a.runner.Context().Err() != nil {
		return draining()
	}
	if why := a.runner.Held(cfg.Profile()); why != "" {
		return pausedProfile(why)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if over := a.full(cfg); over != nil {
		return over
	}
	return nil
}

// admit acquires a concurrency slot for the profile or returns 429 Too Many Requests if MaxRuns is reached.
func (a *API) admit(cfg *config.Config) (release func(), err error) {
	profile := cfg.Profile()
	a.mu.Lock()
	defer a.mu.Unlock()
	if over := a.full(cfg); over != nil {
		return nil, over
	}
	a.answering[profile]++
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.answering[profile]--
			a.lastDone = time.Now()
			a.mu.Unlock()
		})
	}, nil
}

// begin dispatches a turn to the runner and returns its handle. The turn runs until completion or explicit stop.
func (a *API) begin(ctx context.Context, cfg *config.Config, ask asking) (*turn, error) {
	if a.runner.Context().Err() != nil {
		return nil, draining()
	}
	if why := a.runner.Held(cfg.Profile()); why != "" {
		return nil, pausedProfile(why)
	}
	release, err := a.admit(cfg)
	if err != nil {
		return nil, err
	}
	t := &turn{api: a, cfg: cfg, steps: newSteps(), done: make(chan struct{}), began: ask.session}
	started := time.Now()
	if store, err := a.runner.Store(cfg); err == nil && ask.session != "" {
		if session, err := store.Get(ctx, ask.session); err == nil {
			t.before = session.GetUsage()
		}
	}
	// Hold step notifications until t.tracked is initialized with the run ID.
	ready := make(chan struct{})
	// Admit the message under the request's API key principal; idempotency deduplication happens before begin.
	request := runner.Request{Profile: cfg.Profile(), Source: Source, Origin: ask.origin, Title: ask.title, Session: ask.session, Text: ask.text,
		Media: ask.media, Author: ask.author, Principal: authority.PrincipalAPI.With(server.KeyID(ctx)), Pinned: ask.pinned,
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
		used := t.used(context.WithoutCancel(ctx))
		a.record(cfg.Profile(), used.Input+used.Output, time.Since(started))
	})
	if err != nil {
		release()
		if errors.Is(err, runner.ErrStopping) {
			return nil, draining()
		}
		return nil, err
	}
	t.run = run
	t.tracked = a.track(cfg, t, strs.Filled(ask.model, modelName(cfg)), ask.session, ownerScope(cfg, ctx), ask.tracked)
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
	return t.reply()
}

// reply returns the finished turn's reply with secrets in its failure text masked, since failure text reaches API clients.
func (t *turn) reply() runner.Reply {
	reply := t.run.Reply
	reply.Failure = scrubbed(t.cfg.Profile(), reply.Failure)
	return reply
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

// used computes token usage delta summed across all sessions entered by the turn across mid-turn compactions.
func (t *turn) used(ctx context.Context) usage {
	store, err := t.api.runner.Store(t.cfg)
	if err != nil {
		return usage{}
	}
	tip := cmp.Or(t.run.Reply.Session, t.run.Current(), t.began)
	if tip == "" {
		return usage{}
	}
	ids := []string{tip}
	if chain, err := store.Lineage(ctx, tip); err == nil && len(chain) > 0 {
		start := 0
		if t.began != "" {
			if idx := slices.Index(chain, t.began); idx >= 0 {
				start = idx
			} else {
				start = len(chain)
			}
		}
		if start < len(chain) {
			ids = chain[start:]
		}
	}
	var out usage
	for _, id := range ids {
		if id == "" {
			continue
		}
		session, err := store.Get(ctx, id)
		if err != nil {
			continue
		}
		after := session.GetUsage()
		inTok := after.GetInput() + after.GetCacheRead() + after.GetCacheWrite()
		outTok := after.GetOutput() + after.GetReasoning()
		if id == t.began && t.before != nil {
			inTok -= t.before.GetInput() + t.before.GetCacheRead() + t.before.GetCacheWrite()
			outTok -= t.before.GetOutput() + t.before.GetReasoning()
		}
		out.Input += max(inTok, 0)
		out.Output += max(outTok, 0)
	}
	return out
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
