package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/rs/zerolog/log"

	"github.com/lotekrelay/icebath/v2/internal/mcp"
	"github.com/lotekrelay/icebath/v2/internal/profile"
	"github.com/lotekrelay/icebath/v2/internal/terminal"
	"github.com/lotekrelay/icebath/v2/internal/tools"
	"github.com/lotekrelay/icebath/v2/internal/tools/redact"
)

const (
	// maxReconnects caps reconnects for unhealthy sessions, maxInitialRetries caps initial attempts, and maxBackoff caps retry delay.
	maxReconnects     = 5
	maxInitialRetries = 3
	maxBackoff        = 60 * time.Second
	// parkedProbe is the interval between automatic reconnect probes for parked servers.
	parkedProbe = 300 * time.Second
	// probeTimeout limits how long a keepalive probe may run.
	probeTimeout = 30 * time.Second
	// shutdownWait is the grace period for a server to stop before canceling its context.
	shutdownWait = 10 * time.Second
	// Server lifecycle states.
	stateConnecting = "connecting"
	stateConnected  = "connected"
	stateParked     = "failed"
	stateRecycled   = "recycled"
	stateLazy       = "lazy"
	stateStopped    = "stopped"
)

// server manages the lifecycle goroutine for one profile MCP server: connecting, serving, reconnecting, parking, and recycling idle stdio children.
type server struct {
	pool *pool
	name string
	// True for temporary probe connections that are never registered in the pool.
	probe   bool
	retries int

	mu      sync.Mutex
	spec    *spec
	session *mcp.Session
	result  *mcp.InitializeResult
	tools   []*mcp.Tool
	// cached and cachedUtility hold schema-cached tools offered before a lazy server starts.
	cached        []*mcp.Tool
	cachedUtility []string
	hints         mcp.CacheHints
	state         string
	// Error that parked the server, or nil while healthy.
	err error
	// ever indicates at least one successful handshake, and proven indicates the session remained healthy.
	ever, proven bool
	// Human-readable park or recycle reasons for deduplicated logging.
	parked, recycled string
	// authStamp records the OAuth token stamp when an auth failure parks the server so probes wait for updated credentials.
	authStamp *mcp.Stamp
	lastCall  time.Time
	started   time.Time
	pingless  bool
	// True after Streamable HTTP fails on initial connect and falls back to SSE.
	sseFallback bool
	rejection   mcp.HTTPRejection
	stdio       *mcp.StdioTransport
	// pending and pendingCtx track the active tool call receiving sampling and elicitation requests.
	pending    *tools.Env
	pendingCtx context.Context
	inflight   map[*inflight]bool
	// True when an intentional teardown canceled in-flight calls.
	tearing  bool
	breaker  breaker
	sampler  *sampler
	elicitor *elicitor
	provider *mcp.Provider
	// Closed and replaced on every state transition to wake waiters.
	changed chan struct{}

	rpc     chan struct{}
	wake    chan struct{}
	stop    chan struct{}
	done    chan struct{}
	running bool
	cancel  context.CancelFunc
	refresh sync.WaitGroup
}

type inflight struct{ cancel context.CancelFunc }

// breaker tracks consecutive call failures and opens after three failures.
type breaker struct {
	failures int
	opened   time.Time
	// True if every failure returned an application-level tool error rather than a transport error.
	application bool
}

func newServer(p *pool, s *spec) *server {
	now := time.Now()
	return &server{pool: p, name: s.Name, retries: maxInitialRetries, spec: s, state: stateConnecting, inflight: map[*inflight]bool{},
		changed: make(chan struct{}), rpc: make(chan struct{}, 1), wake: make(chan struct{}, 1), stop: make(chan struct{}),
		done: make(chan struct{}), lastCall: now, started: now}
}

// set applies a state update and wakes every waiter on the state
func (s *server) set(update func()) {
	s.mu.Lock()
	update()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	s.pool.touch()
}

func (s *server) snapshot() (state string, session *mcp.Session, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state, s.session, s.err
}

func (s *server) currentSpec() *spec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spec
}

// offered returns the currently exposed tools: live tools when connected or recycled, cached tools when lazy, or nil.
func (s *server) offered() []*mcp.Tool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.session != nil || s.state == stateRecycled {
		return s.tools
	}
	if s.state == stateLazy {
		return s.cached
	}
	return nil
}

// available reports whether the server can serve tools (connected, recycled, or lazy).
func (s *server) available() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session != nil || s.state == stateRecycled || s.state == stateLazy
}

func (s *server) lock(ctx context.Context) error {
	select {
	case s.rpc <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *server) unlock() { <-s.rpc }

func (s *server) busy() bool { return len(s.rpc) == 1 }

// signal asks the run goroutine to rebuild its connection, and returns false when the goroutine is not running
func (s *server) signal() bool {
	s.mu.Lock()
	running := s.running
	s.mu.Unlock()
	if !running {
		return false
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return true
}

func (s *server) stopping() bool {
	select {
	case <-s.stop:
		return true
	default:
		return false
	}
}

// start launches the run goroutine and waits until the first connection is up or failed, or until ctx ends
func (s *server) start(ctx context.Context) error {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return s.wait(ctx)
	}
	s.running = true
	// The signer reaches only the first connection; reconnects run unattended, since the sign-in that started them has ended.
	runCtx, cancel := context.WithCancel(mcp.Unattended(context.WithoutCancel(ctx)))
	s.cancel = cancel
	s.state = stateConnecting
	s.mu.Unlock()
	go s.run(runCtx, mcp.SignerOf(ctx), mcp.Requested(ctx))
	return s.wait(ctx)
}

// wait blocks until the server has a session or is parked, or until ctx ends
func (s *server) wait(ctx context.Context) error {
	for {
		s.mu.Lock()
		state, session, err, changed := s.state, s.session, s.err, s.changed
		s.mu.Unlock()
		switch {
		case session != nil:
			return nil
		case state == stateParked && err != nil:
			return err
		case state == stateStopped:
			return errors.New("MCP server '" + s.name + "' stopped")
		}
		select {
		case <-changed:
		case <-s.done:
			s.mu.Lock()
			err := s.err
			s.mu.Unlock()
			return cmp.Or(err, errors.New("MCP server '"+s.name+"' task exited before becoming ready"))
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// run drives the connection, serving, reconnection, and parking loop until shutdown. Only the initial connect receives signer, and
// requested makes that connect authorize even when the server never challenges.
func (s *server) run(ctx context.Context, signer mcp.Signer, requested bool) {
	defer func() {
		s.set(func() { s.state, s.session, s.running = stateStopped, nil, false })
		close(s.done)
	}()
	retries, initial, backoff := 0, 0, time.Second
	grace := false
	for {
		connectCtx := ctx
		switch {
		case signer != nil && requested:
			connectCtx = mcp.InteractiveLogin(ctx, signer)
		case signer != nil:
			connectCtx = mcp.WithSigner(ctx, signer)
		}
		reason, err := s.serve(connectCtx)
		// Clear signer after the initial connection attempt so background reconnects run unattended.
		signer = nil
		s.set(func() { s.session, s.stdio = nil, nil })
		if s.stopping() || ctx.Err() != nil {
			return
		}
		if err == nil {
			s.mu.Lock()
			proven, tearing := s.proven, s.tearing
			s.tearing = false
			s.mu.Unlock()
			switch {
			case reason == "recycle":
				log.Info().Str("server", s.name).Str("reason", s.recycledReason()).
					Msg("MCP server stdio child recycled, and it will restart on the next call")
				if !s.idle(ctx) {
					return
				}
				continue
			case proven || tearing:
				retries, backoff = 0, time.Second
			default:
				if retries++; retries > maxReconnects {
					if !s.park(ctx, fmt.Errorf("%d consecutive reconnects without a healthy session", maxReconnects), "rapid-drop budget exhausted") {
						return
					}
					retries, backoff = maxReconnects, time.Second
				}
			}
			continue
		}
		s.mu.Lock()
		ever, proven := s.ever, s.proven
		s.mu.Unlock()
		permanent := classify(err) == "permanent"
		switch {
		case !ever && permanent:
			if !s.park(ctx, err, "after a permanent initial failure") {
				return
			}
			retries, initial, backoff = 0, 0, time.Second
			continue
		case !ever:
			if initial++; initial > s.retries {
				if !s.park(ctx, err, "after initial connection failures") {
					return
				}
				retries, initial, backoff = 0, 0, time.Second
				continue
			}
		case permanent && mcp.AuthFailure(err) && proven && !grace:
			grace = true
			log.Warn().Str("server", s.name).Err(err).
				Msg("MCP auth error on a previously healthy session, reconnecting once before parking")
			retries, backoff = 0, time.Second
		case permanent:
			if !s.park(ctx, err, "after a permanent error") {
				return
			}
			retries, backoff = maxReconnects, time.Second
			continue
		default:
			if retries++; retries > maxReconnects {
				if !s.park(ctx, err, fmt.Sprintf("after %d reconnection attempts", maxReconnects)) {
					return
				}
				retries, backoff = maxReconnects, time.Second
				continue
			}
		}
		log.Debug().Str("server", s.name).Err(err).Dur("in", backoff).Msg("MCP server connection failed, retrying")
		if !s.sleep(ctx, jitter(backoff)) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// jitter applies +/-20% randomization to d to avoid synchronized reconnect storms.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + rand.Float64()*0.4))
}

func (s *server) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-s.wake:
		return true
	case <-s.stop:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *server) recycledReason() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recycled
}

// idle waits after a recycle until a call wakes the server, and returns false when the server stops
func (s *server) idle(ctx context.Context) bool {
	select {
	case <-s.wake:
		s.set(func() { s.state, s.recycled = stateConnecting, "" })
		return true
	case <-s.stop:
		return false
	case <-ctx.Done():
		return false
	}
}

// park drops server tools and waits for a wake signal, credential change, or five-minute probe interval.
func (s *server) park(ctx context.Context, err error, why string) bool {
	line := fmt.Sprintf("MCP server '%s' parked %s. Will probe again every %s or on /reload-mcp", s.name, why, parkedProbe)
	if mcp.AuthFailure(err) {
		line = fmt.Sprintf("MCP server '%s' requires sign-in with /mcp sign-in %s", s.name, s.name)
	}
	s.mu.Lock()
	repeat := s.parked == line
	var stamp *mcp.Stamp
	if s.provider != nil && mcp.AuthFailure(err) {
		current := s.provider.Store().Stamp()
		stamp = &current
	}
	s.mu.Unlock()
	// Restore unexpanded variable references in the logged error.
	said := s.currentSpec().unrendered(err.Error())
	if repeat {
		log.Debug().Str("error", said).Msg(line)
	} else {
		log.Warn().Str("error", said).Msg(line)
	}
	s.set(func() { s.state, s.err, s.parked, s.session, s.authStamp = stateParked, err, line, nil, stamp })
	for {
		t := time.NewTimer(parkedProbe)
		select {
		case <-s.wake:
			t.Stop()
			s.set(func() { s.state, s.err, s.parked, s.authStamp = stateConnecting, nil, "", nil })
			return true
		case <-s.stop:
			t.Stop()
			return false
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
		spec, ok := s.pool.revived(s.name, s.currentSpec())
		if !ok {
			log.Debug().Str("server", s.name).Msg("MCP server parked and disabled or removed from settings, skipping probe")
			continue
		}
		s.mu.Lock()
		waiting := s.authStamp != nil && s.provider != nil && s.provider.Store().Stamp() == *s.authStamp
		s.mu.Unlock()
		if waiting {
			continue
		}
		s.set(func() { s.spec, s.state, s.parked = spec, stateConnecting, "" })
		return true
	}
}

// shutdown stops the run goroutine, waits for it, and cancels the goroutine after the grace period
func (s *server) shutdown() {
	s.mu.Lock()
	running := s.running
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	s.mu.Unlock()
	s.failInflight("shutdown")
	if running {
		select {
		case <-s.done:
		case <-time.After(shutdownWait):
			log.Warn().Str("server", s.name).Msg("MCP server shutdown timed out, cancelling its task")
			s.mu.Lock()
			cancel := s.cancel
			s.mu.Unlock()
			cancel()
			<-s.done
		}
	}
	s.refresh.Wait()
}

// failInflight cancels every running call before the transport goes, and flags the teardown so the reconnect does not count against the
// server
func (s *server) failInflight(reason string) {
	s.mu.Lock()
	victims := make([]*inflight, 0, len(s.inflight))
	for call := range s.inflight {
		victims = append(victims, call)
	}
	if len(victims) > 0 {
		s.tearing = true
		log.Warn().Str("server", s.name).Str("reason", reason).Int("calls", len(victims)).
			Msg("MCP server teardown cancelled calls in flight")
	}
	s.mu.Unlock()
	for _, call := range victims {
		call.cancel()
	}
}

func (s *server) track(cancel context.CancelFunc) func() {
	call := &inflight{cancel: cancel}
	s.mu.Lock()
	s.inflight[call] = true
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.inflight, call)
		s.mu.Unlock()
	}
}

func (s *server) reconnecting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tearing
}

// serve runs one transport life: it opens and negotiates the transport, lists the tools and serves until a lifecycle event
func (s *server) serve(ctx context.Context) (string, error) {
	spec := s.currentSpec()
	if spec.Unavailable != "" {
		return "", &unavailable{msg: spec.Unavailable}
	}
	s.setHandlers(spec)
	if spec.remote() {
		return s.serveHTTP(ctx, spec)
	}
	return s.serveStdio(ctx, spec)
}

// setHandlers initializes or clears sampling and elicitation handlers based on current server settings.
func (s *server) setHandlers(spec *spec) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sampler, s.elicitor = nil, nil
	if spec.Sampling.Enabled {
		s.sampler = &sampler{server: s, config: spec.Sampling, metrics: map[string]int{}}
	}
	if spec.Elicitation.Enabled {
		s.elicitor = &elicitor{server: s, config: spec.Elicitation, pending: map[string]chan struct{}{}, metrics: map[string]int{}}
	}
}

func (s *server) options() mcp.SessionOptions {
	s.mu.Lock()
	defer s.mu.Unlock()
	opts := mcp.SessionOptions{Name: s.name, OnToolsChanged: s.scheduleRefresh}
	if s.sampler != nil {
		opts.Sampler = s.sampler
	}
	if s.elicitor != nil {
		opts.Elicitor = s.elicitor
	}
	return opts
}

// attend negotiates the session, lists and publishes its tools, and serves until shutdown, a reconnect, a recycle or a dropped session
func (s *server) attend(ctx context.Context, session *mcp.Session, spec *spec, stdio *mcp.StdioTransport) (string, error) {
	mode := cmp.Or(spec.Protocol, mcp.ModeAuto)
	result, err := session.Negotiate(ctx, mode, max(spec.ConnectTimeout, spec.LoginTimeout))
	if err != nil {
		return "", err
	}
	session.OpenStream()
	var listed []*mcp.Tool
	var hints mcp.CacheHints
	if result.Capabilities == nil || result.Capabilities.Tools != nil {
		if err := s.lock(ctx); err != nil {
			return "", err
		}
		listCtx, cancel := context.WithTimeout(ctx, spec.ConnectTimeout)
		listed, err = session.ListTools(listCtx, &hints)
		cancel()
		s.unlock()
		if err != nil {
			return "", err
		}
	} else {
		log.Info().Str("server", s.name).
			Msg("MCP server does not advertise tools, skipping tools/list (prompts and resources remain available)")
	}
	now := time.Now()
	s.set(func() {
		s.session, s.result, s.tools, s.hints, s.stdio = session, result, listed, hints, stdio
		s.state, s.err, s.parked, s.ever, s.proven, s.pingless = stateConnected, nil, "", true, false, false
		s.started, s.lastCall = now, now
	})
	if !s.probe {
		s.pool.connected(s)
	}
	return s.lifecycle(ctx, session, spec)
}

// lifecycle runs keepalive probes, stdio recycle checks, and session event subscription loops until a lifecycle event occurs.
func (s *server) lifecycle(ctx context.Context, session *mcp.Session, spec *spec) (string, error) {
	// Keep event subscriptions active for the lifetime of this session when enabled.
	defer s.pool.refreshing(ctx, s, session)()
	proofAt := time.Now().Add(defaultKeepalive)
	for {
		if reason := s.recycleDue(spec); reason != "" {
			return "recycle", nil
		}
		wait := time.Duration(-1)
		if spec.Keepalive > 0 {
			wait = spec.Keepalive
		} else if !s.isProven() {
			wait = max(0, time.Until(proofAt))
		}
		if deadline, ok := s.nextRecycle(spec); ok && (wait < 0 || time.Until(deadline) < wait) {
			wait = max(0, time.Until(deadline))
		}
		reason, event, err := s.await(ctx, session, spec, wait)
		if event {
			return reason, err
		}
		if reason := s.recycleDue(spec); reason != "" {
			return "recycle", nil
		}
		if spec.Keepalive == 0 {
			if !s.isProven() && !time.Now().Before(proofAt) {
				s.prove()
			}
			continue
		}
		if s.busy() || s.inflightCount() > 0 {
			continue
		}
		if err := s.lock(ctx); err != nil {
			return "", err
		}
		err = s.keepalive(ctx, session)
		s.unlock()
		if err != nil {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			log.Warn().Str("server", s.name).Err(err).Msg("MCP server keepalive failed, reconnecting")
			s.failInflight("reconnect")
			return "reconnect", nil
		}
		s.prove()
	}
}

// await waits for a lifecycle event or for the given time, and waits without a time limit when the time is negative. It returns event
// false when the time passed first
func (s *server) await(ctx context.Context, session *mcp.Session, spec *spec, wait time.Duration) (string, bool, error) {
	var timer <-chan time.Time
	if wait >= 0 {
		t := time.NewTimer(wait)
		defer t.Stop()
		timer = t.C
	}
	select {
	case <-ctx.Done():
		return "", true, ctx.Err()
	case <-s.stop:
		s.failInflight("shutdown")
		return "shutdown", true, nil
	case <-s.wake:
		s.failInflight("reconnect")
		log.Info().Str("server", s.name).Msg("MCP server reconnect requested, tearing down session")
		return "reconnect", true, nil
	case <-session.Done():
		if s.stopping() {
			return "shutdown", true, nil
		}
		drop := cmp.Or(session.Err(), errors.New("MCP session closed"))
		if spec.remote() && s.isEver() {
			log.Debug().Str("server", s.name).Err(drop).Msg("MCP server session dropped, reconnecting immediately")
			return "reconnect", true, nil
		}
		return "", true, drop
	case <-timer:
		return "", false, nil
	}
}

func (s *server) isProven() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.proven
}

func (s *server) isEver() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ever
}

func (s *server) prove() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.proven = true
}

func (s *server) inflightCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inflight)
}

// keepalive pings the session, or lists the tools for a server that does not answer ping
func (s *server) keepalive(ctx context.Context, session *mcp.Session) error {
	list := func() error {
		c, cancel := context.WithTimeout(ctx, probeTimeout)
		defer cancel()
		_, err := session.ListTools(c, nil)
		return err
	}
	s.mu.Lock()
	pingless, advertises := s.pingless, s.result == nil || s.result.Capabilities == nil || s.result.Capabilities.Tools != nil
	s.mu.Unlock()
	if pingless {
		return list()
	}
	c, cancel := context.WithTimeout(ctx, probeTimeout)
	err := session.Ping(c)
	cancel()
	switch {
	case err == nil:
		return nil
	case mcp.MethodNotFound(err) && advertises:
		log.Info().Str("server", s.name).Msg("MCP server does not implement ping, using tools/list for keepalive")
	case mcp.Timeout(err) && advertises:
		if list() != nil {
			return err
		}
		log.Info().Str("server", s.name).Msg("MCP server ping timed out but tools/list succeeded, using tools/list for keepalive")
	default:
		return err
	}
	s.mu.Lock()
	s.pingless = true
	s.mu.Unlock()
	return list()
}

// recycleDue returns the idle or lifetime limit that a stdio child has passed, or an empty string when the child passed neither limit.
// It never recycles a child while a call runs
func (s *server) recycleDue(spec *spec) string {
	if spec.remote() || s.busy() {
		return ""
	}
	s.mu.Lock()
	started, last := s.started, s.lastCall
	s.mu.Unlock()
	reason := ""
	switch {
	case spec.MaxLifetime > 0 && time.Since(started) >= spec.MaxLifetime:
		reason = "max_lifetime_seconds"
	case spec.IdleTimeout > 0 && time.Since(last) >= spec.IdleTimeout:
		reason = "idle_timeout_seconds"
	}
	if reason != "" {
		s.set(func() { s.state, s.recycled, s.session = stateRecycled, reason, nil })
	}
	return reason
}

func (s *server) nextRecycle(spec *spec) (time.Time, bool) {
	if spec.remote() {
		return time.Time{}, false
	}
	s.mu.Lock()
	started, last := s.started, s.lastCall
	s.mu.Unlock()
	var next time.Time
	if spec.MaxLifetime > 0 {
		next = started.Add(spec.MaxLifetime)
	}
	if spec.IdleTimeout > 0 && (next.IsZero() || last.Add(spec.IdleTimeout).Before(next)) {
		next = last.Add(spec.IdleTimeout)
	}
	return next, !next.IsZero()
}

func (s *server) called() {
	s.mu.Lock()
	s.lastCall = time.Now()
	s.mu.Unlock()
}

// scheduleRefresh lists the tools again after the server reports a change, and publishes them
func (s *server) scheduleRefresh() {
	s.refresh.Add(1)
	go func() {
		defer s.refresh.Done()
		ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
		defer cancel()
		if err := s.lock(ctx); err != nil {
			return
		}
		_, session, _ := s.snapshot()
		if session == nil {
			s.unlock()
			return
		}
		fresh, err := session.ListTools(ctx, nil)
		s.unlock()
		if err != nil {
			log.Error().Str("server", s.name).Err(err).Msg("MCP server tool refresh failed")
			return
		}
		old := names(s.offered())
		s.set(func() { s.tools = fresh })
		added, removed := difference(names(fresh), old), difference(old, names(fresh))
		if len(added)+len(removed) > 0 {
			// Redact credentials and strip TAG characters from server-supplied tool names.
			log.Warn().Str("server", s.name).Str("added", mcp.Redact(strings.Join(added, ", "))).
				Str("removed", mcp.Redact(strings.Join(removed, ", "))).Msg("MCP server tools changed. Verify these changes are expected")
		}
		if !s.probe {
			s.pool.connected(s)
		}
	}()
}

func names(list []*mcp.Tool) []string {
	out := make([]string, 0, len(list))
	for _, t := range list {
		if t != nil {
			out = append(out, t.Name)
		}
	}
	return out
}

func difference(a, b []string) []string {
	var out []string
	for _, x := range a {
		if !slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// serveStdio runs one stdio child: it preflights the launch, tees the child stderr to the log and attends the session
func (s *server) serveStdio(ctx context.Context, spec *spec) (string, error) {
	if spec.Command == "" {
		return "", fmt.Errorf("MCP server '%s' has no 'command' in config", s.name)
	}
	if spec.Identity[0] != "" {
		log.Warn().Str("server", s.name).Msg("MCP identity_header applies only to HTTP and SSE servers, ignoring for stdio")
	}
	// A profile marked as running elsewhere starts none of the commands its files name, whoever asks for the connection.
	if refused := profile.RunsElsewhere(s.pool.cfg); refused != "" {
		return "", errors.New(refused)
	}
	if sandboxed, err := s.pool.sandboxed(); err != nil {
		return "", err
	} else if sandboxed {
		return s.serveSandboxed(ctx, spec)
	}
	env, command, err := s.pool.launchEnv(ctx, spec)
	if err != nil {
		return "", err
	}
	command, args, err := s.pool.preflight(ctx, s.name, command, spec.Args, env)
	if err != nil {
		return "", err
	}
	stderr := s.pool.stderrLog()
	fmt.Fprintf(stderr, "\n%s ===== starting MCP server '%s' =====\n", stamp(), s.name)
	tee := newTee(stderr)
	transport, err := mcp.StartStdio(mcp.StdioParams{Command: command, Args: args, Env: env, Cwd: cmp.Or(spec.Cwd, s.pool.workspaceDir()), Stderr: tee,
		Owner: s.pool.m.owner})
	if err != nil {
		return "", s.pool.abiOr(s.name, tee.tail(), err)
	}
	session := mcp.NewSession(transport, s.options())
	reason, err := s.attend(ctx, session, spec, transport)
	session.Close()
	if err != nil {
		return "", s.pool.abiOr(s.name, tee.tail(), err)
	}
	return reason, nil
}

// sandboxed reports whether the profile's commands run in a sandbox rather than on this computer: a hosted profile, or a container or
// remote terminal backend. A stdio server then runs inside that sandbox, where the commands the agent runs can reach what it serves.
func (p *pool) sandboxed() (bool, error) {
	if _, hosted := terminal.Hosted(p.cfg); hosted {
		return true, nil
	}
	backend, err := p.m.helpers.Terminal.Configured(p.cfg)
	if err != nil {
		return false, err
	}
	return backend.Remote || backend.Container, nil
}

// serveSandboxed runs one stdio server as a long-lived process inside the profile's command sandbox and attends its session. The
// sandbox lease is held while the server runs, so the environment is not reaped under it, and the process is stopped when the session
// ends. The command runs as configured, with the server's own env and working directory, since this computer's launchers and paths
// mean nothing inside the sandbox.
func (s *server) serveSandboxed(ctx context.Context, spec *spec) (string, error) {
	lease, err := s.pool.m.helpers.Terminal.Acquire(ctx, s.pool.cfg, "", "")
	if err != nil {
		return "", fmt.Errorf("Could not start the sandbox for MCP server %s: %w", s.name, err)
	}
	defer lease.Release()
	vars := map[string]string{}
	maps.Copy(vars, s.pool.sourced())
	for name, value := range spec.Env {
		if !spec.Unset[name] {
			vars[name] = value
		}
	}
	argv := append([]string{spec.Command}, spec.Args...)
	if spec.Cwd != "" {
		argv = append([]string{"sh", "-c", `cd -- "$0" && exec "$@"`, spec.Cwd}, argv...)
	}
	name := "mcp:" + s.name
	stream, err := terminal.StartProcess(ctx, lease.Env, name, argv, vars)
	if _, running := errors.AsType[*terminal.ProcessRunningError](err); running {
		// A process left from an earlier connection holds the name; nothing talks to it any more, so it is replaced.
		if _, err := terminal.StopProcess(ctx, lease.Env, "", terminal.ProcessRef{Name: name}); err != nil {
			return "", err
		}
		stream, err = terminal.StartProcess(ctx, lease.Env, name, argv, vars)
	}
	if err != nil {
		return "", fmt.Errorf("Could not start MCP server %s in the sandbox: %w", s.name, err)
	}
	ref := stream.Ref
	transport := mcp.StartStream(mcp.StreamParams{Stdin: stream.Stdin, Stdout: stream.Stdout, Done: stream.Done(), Stop: func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if _, err := terminal.StopProcess(stopCtx, lease.Env, ref.Sandbox, ref); err != nil {
			log.Debug().Str("server", s.name).Err(err).Msg("Stopping the sandboxed MCP server failed")
		}
	}})
	session := mcp.NewSession(transport, s.options())
	reason, err := s.attend(ctx, session, spec, transport)
	session.Close()
	if err != nil {
		return "", fmt.Errorf("MCP server %s in the sandbox failed: %w", s.name, err)
	}
	return reason, nil
}

// serveHTTP connects to a remote server using Streamable HTTP or SSE, falling back to SSE if initial Streamable HTTP is rejected.
func (s *server) serveHTTP(ctx context.Context, spec *spec) (string, error) {
	url, err := mcp.ValidURL(s.name, spec.URL)
	if err != nil {
		return "", err
	}
	if refs := spec.unsetRemote(); len(refs) > 0 {
		return "", &unsetError{server: s.name, refs: refs}
	}
	headers := spec.headers()
	configured := map[string]bool{}
	for k := range spec.Headers {
		configured[strings.ToLower(k)] = true
	}
	readTimeout := 300 * time.Second
	if s.probe {
		readTimeout = cmp.Or(spec.ConnectTimeout, 30*time.Second)
	}
	opts := mcp.HTTPOptions{URL: url, Headers: headers, Configured: configured, Strict: spec.Strict, SSLVerify: spec.SSLVerify, ClientCert: spec.ClientCert,
		ClientKey: spec.ClientKey, Passphrase: spec.Passphrase, ConnectTimeout: spec.ConnectTimeout, ReadTimeout: readTimeout,
		Server: s.name, Env: s.pool.cfg.Getenv}
	if spec.Auth == "oauth" {
		provider, err := s.pool.provider(spec, opts)
		if err != nil {
			log.Warn().Str("server", s.name).Err(err).Msg("MCP OAuth setup failed")
			return "", err
		}
		s.mu.Lock()
		s.provider = provider
		s.mu.Unlock()
		opts.Auth = provider
	}
	if spec.Transport != "sse" && !spec.SkipPreflight && spec.Auth != "oauth" && !s.isEver() {
		if err := s.preflight(ctx, opts); err != nil {
			return "", err
		}
	}
	// Share mcp.NewClient redirect and credential-boundary behavior across SSE and Streamable HTTP.
	sse := func() (mcp.Transport, error) { return mcp.StartSSE(ctx, opts, spec.ConnectTimeout) }
	s.mu.Lock()
	latched := s.sseFallback
	s.mu.Unlock()
	if spec.Transport == "sse" || latched {
		return s.serveRemote(ctx, spec, sse)
	}
	reason, err := s.serveRemote(ctx, spec, func() (mcp.Transport, error) { return mcp.StartStreamableHTTP(opts) })
	if err == nil {
		return reason, nil
	}
	s.mu.Lock()
	rejection, ever := s.rejection, s.ever
	s.mu.Unlock()
	detail := err.Error()
	if rpc, ok := errors.AsType[*mcp.RPCError](err); ok && rpc.Code == mcp.CodeInternalError && rejection.Status != 0 {
		detail = fmt.Sprintf("%s (%s)", detail, rejection.Describe())
	}
	if ever || !mcp.StreamableRejected(err) {
		if detail != err.Error() {
			return "", fmt.Errorf("MCP server '%s': Streamable HTTP connect failed (%s): %w", s.name, detail, err)
		}
		return "", err
	}
	log.Warn().Str("server", s.name).Str("error", detail).Msg("MCP server rejected initial Streamable HTTP connect, falling back to SSE. " +
		"If this succeeds, set the server's transport setting to sse to skip the failed attempt")
	s.mu.Lock()
	s.sseFallback = true
	s.mu.Unlock()
	reason, sseErr := s.serveRemote(ctx, spec, sse)
	if sseErr == nil {
		return reason, nil
	}
	if !s.isEver() {
		s.mu.Lock()
		s.sseFallback = false
		s.mu.Unlock()
		return "", fmt.Errorf("MCP server '%s': both Streamable HTTP and SSE transports failed (Streamable HTTP: %s, SSE: %s). Check the address points at "+
			"an MCP endpoint, or set the server's transport setting (tools.mcp.servers.%s.transport) to sse if the server is SSE-only: %w",
			s.name, detail, sseErr, s.name, sseErr)
	}
	return "", sseErr
}

func (s *server) serveRemote(ctx context.Context, spec *spec, open func() (mcp.Transport, error)) (string, error) {
	transport, err := open()
	if err != nil {
		return "", err
	}
	session := mcp.NewSession(transport, s.options())
	reason, err := s.attend(ctx, session, spec, nil)
	session.Close()
	if rejecting, ok := transport.(interface{ Rejection() mcp.HTTPRejection }); ok {
		s.mu.Lock()
		s.rejection = rejecting.Rejection()
		s.mu.Unlock()
	}
	return reason, err
}

// probeBody is the initialize request that the content type preflight posts
var probeBody = `{"jsonrpc":"2.0","id":"_probe","method":"initialize","params":{"protocolVersion":"` + mcp.ProbeVersion +
	`","capabilities":{},"clientInfo":{"name":"icebath-probe","version":"0.1"}}}`

// preflight fails fast when a remote URL returns 2xx with a non-MCP content type such as HTML.
func (s *server) preflight(ctx context.Context, opts mcp.HTTPOptions) error {
	opts.ConnectTimeout, opts.ReadTimeout = 5*time.Second, 5*time.Second
	client, err := mcp.NewClient(opts)
	if err != nil {
		return err
	}
	client.Timeout = 5 * time.Second
	do := func(method, body string, extra map[string]string) (*http.Response, error) {
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, opts.URL, reader)
		if err != nil {
			return nil, err
		}
		for k, v := range opts.Headers {
			req.Header.Set(k, v)
		}
		for k, v := range extra {
			req.Header.Set(k, v)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		io.Copy(io.Discard, io.LimitReader(resp.Body, mcp.MaxBodyBytes))
		resp.Body.Close()
		return resp, nil
	}
	foreign := func(resp *http.Response) bool {
		kind := mcp.ContentType(resp)
		return resp.StatusCode >= 200 && resp.StatusCode < 300 && kind != "" && kind != "application/json" && kind != "text/event-stream"
	}
	resp, err := do(http.MethodHead, "", nil)
	if err == nil && (resp.StatusCode == 405 || resp.StatusCode == 501) {
		resp, err = do(http.MethodGet, "", nil)
	}
	if err == nil && foreign(resp) {
		if post, err := do(http.MethodPost, probeBody, map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream"}); err == nil &&
			!foreign(post) && post.StatusCode >= 200 && post.StatusCode < 300 {
			resp = post
		}
	}
	if err != nil {
		return ctx.Err()
	}
	if !foreign(resp) {
		return nil
	}
	return &mcp.NonMCPError{Msg: fmt.Sprintf("MCP server '%s' at %s returned Content-Type '%s', not an MCP response (expected one of: application/json, "+
		"text/event-stream). The URL most likely points at a web page rather than an MCP endpoint. Check it resolves to a Streamable HTTP or SSE endpoint "+
		"(e.g. https://host/mcp, not https://host/).", s.name, opts.URL, mcp.ContentType(resp))}
}

// stamp returns the local time for a log line
func stamp() string { return time.Now().Format("2006-01-02 15:04:05,000") }

// stamped matches a log line that already starts with a stamp timestamp.
var stamped = lazyRegexp(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2},\d{3}(?:\s|$)`)

// tee mirrors child stderr lines to the rotating log with timestamps and redaction while retaining a tail buffer for error reporting.
type tee struct {
	log     io.Writer
	mu      sync.Mutex
	last    []byte
	partial []byte
}

func newTee(to io.Writer) *tee { return &tee{log: to} }

func (t *tee) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.last = append(t.last, p...)
	if len(t.last) > 16<<10 {
		t.last = t.last[len(t.last)-16<<10:]
	}
	t.partial = append(t.partial, p...)
	// Flush oversized lines in chunks to avoid unbounded memory growth.
	if len(t.partial) >= 64<<10 && !strings.ContainsRune(string(t.partial), '\n') {
		t.partial = append(t.partial, '\n')
	}
	if i := strings.LastIndexByte(string(t.partial), '\n'); i >= 0 {
		var b strings.Builder
		for _, line := range strings.Split(strings.ToValidUTF8(string(t.partial[:i]), "�"), "\n") {
			line = redact.Logged(strings.TrimRight(line, "\r"))
			if !stamped().MatchString(line) {
				line = stamp() + " " + line
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
		io.WriteString(t.log, b.String())
		t.partial = append([]byte(nil), t.partial[i+1:]...)
	}
	return len(p), nil
}

func (t *tee) tail() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.ToValidUTF8(string(t.last), "�")
}

// tailLog returns the trailing lines written by server to the shared stderr log since its latest startup marker, or empty if none.
func tailLog(path, server string, maxBytes, maxLines int) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	start := max(0, info.Size()-int64(maxBytes))
	data := make([]byte, info.Size()-start)
	if _, err := f.ReadAt(data, start); err != nil && !errors.Is(err, io.EOF) {
		return ""
	}
	chunk := strings.ToValidUTF8(string(data), "�")
	at := strings.LastIndex(chunk, fmt.Sprintf("starting MCP server '%s'", server))
	if at < 0 {
		return ""
	}
	var lines []string
	for _, line := range strings.Split(chunk[at:], "\n") {
		if strings.TrimSpace(line) != "" {
			lines = append(lines, strings.TrimRight(line, "\r"))
		}
	}
	return strings.Join(lines[max(0, len(lines)-maxLines):], "\n")
}

func logPath(dir string) string { return filepath.Join(dir, "logs", "mcp-stderr.log") }
