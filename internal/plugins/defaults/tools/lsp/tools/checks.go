package tools

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"
)

// Write budget for inline diagnostics and per-file verdict cache cap.
const (
	writeBudget = 80 * time.Millisecond
	inlineGrace = 80 * time.Millisecond
	verdictCap  = 256
)

// inlineWait returns the remaining inline wait time for a write, or inlineGrace if started is zero.
func inlineWait(started time.Time) time.Duration {
	if started.IsZero() {
		return inlineGrace
	}
	return max(0, min(inlineGrace, time.Until(started.Add(writeBudget))))
}

// carried stores an undelivered diagnostic note and the pre-edit baseline text.
type carried struct {
	text   string
	before *string
}

// result is the outcome of a single diagnostic check.
type result struct {
	diags   []diagnostic
	verdict bool
	before  *string
	// Replaced by a newer check for the same session and file.
	superseded bool
	// Undelivered notes returned when the check did not produce a verdict.
	carry []carried
}

// inflight tracks a diagnostic check currently in progress.
type inflight struct {
	done       chan struct{}
	result     *result
	err        error
	before     *string
	carry      []carried
	superseded bool
}

func (f *inflight) finished() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// verdict caches the last diagnostics for a file, keyed by server ID and content digest.
type verdict struct {
	path   string
	server string
	digest string
	diags  []diagnostic
}

// checks tracks cached verdicts, active checks per file and session, and the latest written content.
type checks struct {
	mu       sync.Mutex
	verdicts *list.List
	index    map[string]*list.Element
	tail     map[string]*inflight
	owned    map[[2]string]*inflight
	newest   map[string]*string
}

func newChecks() *checks {
	return &checks{verdicts: list.New(), index: map[string]*list.Element{}, tail: map[string]*inflight{}, owned: map[[2]string]*inflight{},
		newest: map[string]*string{}}
}

func digest(text string) string {
	sum := sha256.Sum256([]byte(asDiskRead(text)))
	return hex.EncodeToString(sum[:])
}

// remember caches the diagnostics for a file version, evicting the oldest entry past verdictCap.
func (c *checks) remember(path, server, text string, diags []diagnostic) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.index[path]; ok {
		c.verdicts.Remove(e)
	}
	c.index[path] = c.verdicts.PushBack(&verdict{path, server, digest(text), append([]diagnostic{}, diags...)})
	for c.verdicts.Len() > verdictCap {
		front := c.verdicts.Front()
		delete(c.index, front.Value.(*verdict).path)
		c.verdicts.Remove(front)
	}
}

// recall returns cached diagnostics for path if the server ID and content digest match.
func (c *checks) recall(path, server, text string) ([]diagnostic, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.index[path]
	if !ok {
		return nil, false
	}
	v := e.Value.(*verdict)
	if v.server != server || v.digest != digest(text) {
		return nil, false
	}
	return append([]diagnostic{}, v.diags...), true
}

func (c *checks) newestFor(path string) *string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.newest[path]
}

// future represents a background diagnostic check.
type future struct {
	done      chan struct{}
	result    *result
	err       error
	cancelled bool
}

// wait waits up to timeout for the check result, returning ready=false if it is still running.
func (f *future) wait(timeout time.Duration) (*result, bool, error) {
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case <-f.done:
	case <-t.C:
		select {
		case <-f.done:
		default:
			return nil, false, nil
		}
	}
	if f.cancelled {
		return nil, true, context.Canceled
	}
	return f.result, true, f.err
}

// then invokes fn asynchronously once the check completes or is cancelled.
func (f *future) then(fn func(res *result, cancelled bool, err error)) {
	go func() {
		<-f.done
		fn(f.result, f.cancelled, f.err)
	}()
}

// startCheck launches a background diagnostic check for a written file, or returns nil if the service is stopped.
func (s *service) startCheck(path string, before, after *string, owner string, carry []carried) *future {
	if s.ctx.Err() != nil {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil
	}
	s.checks.mu.Lock()
	if after != nil {
		s.checks.newest[abs] = after
	} else {
		delete(s.checks.newest, abs)
	}
	s.checks.mu.Unlock()
	f := &future{done: make(chan struct{})}
	carry = append([]carried{}, carry...)
	s.work.Add(1)
	go func() {
		defer s.work.Done()
		defer close(f.done)
		res, err := s.serialized(s.ctx, abs, before, after, owner, carry)
		if err != nil && cancelled(err) {
			f.cancelled = true
			return
		}
		f.result, f.err = res, err
	}()
	return f
}

// serialized waits for prior checks on the file, supersedes any active check for the same session, and runs the LSP check.
func (s *service) serialized(ctx context.Context, abs string, before, after *string, owner string, carry []carried) (res *result, err error) {
	c := s.checks
	baseline := before
	if len(carry) > 0 {
		baseline = carry[0].before
	}
	c.mu.Lock()
	tail := c.tail[abs]
	if tail != nil && tail.finished() {
		tail = nil
	}
	var prev *inflight
	if owner != "" {
		prev = c.owned[[2]string{owner, abs}]
	}
	if prev != nil && !prev.finished() {
		prev.superseded = true
		baseline = prev.before
		carry = append(append([]carried{}, prev.carry...), carry...)
	} else {
		prev = nil
	}
	me := &inflight{done: make(chan struct{}), before: baseline, carry: carry}
	c.tail[abs] = me
	if owner != "" {
		c.owned[[2]string{owner, abs}] = me
	}
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.tail[abs] == me {
			delete(c.tail, abs)
			if after != nil && c.newest[abs] == after {
				delete(c.newest, abs)
			}
		}
		if owner != "" && c.owned[[2]string{owner, abs}] == me {
			delete(c.owned, [2]string{owner, abs})
		}
		me.result, me.err = res, err
		c.mu.Unlock()
		close(me.done)
	}()
	for _, w := range []*inflight{prev, tail} {
		if w == nil {
			continue
		}
		select {
		case <-w.done:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	var earlier *result
	c.mu.Lock()
	if prev != nil && prev.err == nil && prev.result != nil && prev.result.verdict {
		earlier = prev.result
	}
	superseded := me.superseded
	c.mu.Unlock()
	if superseded {
		if earlier != nil {
			return &result{diags: earlier.diags, verdict: true, before: earlier.before, superseded: true}, nil
		}
		return &result{before: baseline, superseded: true}, nil
	}
	budget := s.budget(abs)
	type outcome struct {
		diags []diagnostic
		ok    bool
	}
	// Track the server used for this check so failures mark it rather than a fallback.
	used := s.serverFor(abs)
	v, cerr := within(ctx, 2*budget+spawnCeiling, func(ctx context.Context) (outcome, error) {
		d, ok, err := s.run(ctx, abs, baseline, after, budget, &used)
		return outcome{d, ok}, err
	})
	if cerr != nil {
		if cancelled(cerr) {
			return nil, cerr
		}
		s.m.logf(zerolog.DebugLevel, "LSP edit check failed for %s: %s", abs, cerr)
		s.breakFor(abs, used, cerr)
		v = outcome{}
	}
	switch {
	case v.ok:
		res = &result{diags: v.diags, verdict: true, before: baseline}
	case earlier != nil:
		res = &result{diags: earlier.diags, verdict: true, before: earlier.before}
	default:
		res = &result{before: baseline, carry: carry}
	}
	c.mu.Lock()
	res.superseded = me.superseded
	c.mu.Unlock()
	if res.superseded {
		res.carry = nil
	}
	return res, nil
}

// run computes diagnostics on after, subtracts baseline diagnostics from before, and updates used to the active server.
func (s *service) run(ctx context.Context, abs string, before, after *string, budget time.Duration, used **server) ([]diagnostic, bool, error) {
	c, srv, err := s.client(ctx, abs, *used)
	*used = srv
	if err != nil || c == nil || srv == nil {
		return nil, false, err
	}
	id := srv.id
	language := srv.languageFor(abs)
	pulls := c.syncs()
	_, opened := c.synced(abs)
	if c.seeds && !opened && !pulls {
		open := before
		if before == nil {
			open = after
		}
		version, err := c.openFile(ctx, abs, language, open)
		if err != nil {
			return nil, false, err
		}
		// Capture the synced text corresponding to the seed diagnostics.
		seedText, seedSynced := c.synced(abs)
		var seed []diagnostic
		seeded := false
		if version == 0 {
			if seed, seeded, err = c.awaitSeed(ctx, abs, budget); err != nil {
				return nil, false, err
			}
		}
		if before == nil {
			if err := s.resync(ctx, c, abs, language); err != nil {
				return nil, false, err
			}
			s.touch(c)
			diagnosed := after
			if seedSynced {
				diagnosed = &seedText
			}
			return s.report(id, abs, dropMixinSelf(abs, diagnosed, seed), seeded)
		}
		if seeded {
			s.checks.remember(abs, id, *before, seed)
		}
	}
	version, err := c.openFile(ctx, abs, language, after)
	if err != nil {
		return nil, false, err
	}
	if err := c.saveFile(ctx, abs); err != nil {
		return nil, false, err
	}
	diags, ok, err := s.verdict(ctx, c, abs, version, budget, pulls)
	if err != nil {
		return nil, false, err
	}
	s.touch(c)
	if !ok {
		if err := s.resync(ctx, c, abs, language); err != nil {
			return nil, false, err
		}
		return s.report(id, abs, nil, false)
	}
	synced, hasSynced := c.synced(abs)
	judged := diags
	if len(diags) > 0 && before != nil && hasSynced {
		baseline, cached := s.checks.recall(abs, id, *before)
		if !cached {
			baseline = []diagnostic{}
			baseVersion, err := c.openFile(ctx, abs, language, before)
			if err != nil {
				return nil, false, err
			}
			base, baseOK, err := s.verdict(ctx, c, abs, baseVersion, budget, pulls)
			if err != nil {
				return nil, false, err
			}
			if baseOK {
				baseline = base
			}
		}
		diags = without(diags, shifted(baseline, lineShift(*before, synced)))
	}
	var diagnosed *string
	if hasSynced {
		s.checks.remember(abs, id, synced, judged)
		diagnosed = &synced
	}
	if err := s.resync(ctx, c, abs, language); err != nil {
		return nil, false, err
	}
	return s.report(id, abs, dropMixinSelf(abs, diagnosed, diags), true)
}

// resync ensures the server has the latest written content for abs, or reads from disk if unknown.
func (s *service) resync(ctx context.Context, c *client, abs, language string) error {
	newest := s.checks.newestFor(abs)
	if newest == nil {
		if _, err := c.openFile(ctx, abs, language, nil); err != nil {
			if cancelled(err) {
				return err
			}
			s.m.logf(zerolog.DebugLevel, "LSP resync failed for %s", abs)
		}
		return nil
	}
	if text, ok := c.synced(abs); !ok || asDiskRead(*newest) != text {
		_, err := c.openFile(ctx, abs, language, newest)
		return err
	}
	return nil
}

// verdict retrieves diagnostics for the synced file version, preferring synchronous pull when supported.
func (s *service) verdict(ctx context.Context, c *client, abs string, version int, budget time.Duration, pulls bool) ([]diagnostic, bool, error) {
	if pulls {
		diags, ok, err := c.syncDiagnostics(ctx, abs, budget)
		if err != nil {
			if _, timedOut := errors.AsType[*timeoutError](err); timedOut {
				return nil, false, nil
			}
			return nil, false, err
		}
		if ok {
			return diags, true, nil
		}
	}
	fresh, err := c.awaitDiagnostics(ctx, abs, version, s.settings.waitMode, budget)
	if err != nil || !fresh {
		return nil, false, err
	}
	return c.diagnosticsFor(abs), true, nil
}

// report logs the check outcome and returns the diagnostics.
func (s *service) report(id, abs string, diags []diagnostic, ok bool) ([]diagnostic, bool, error) {
	switch {
	case !ok:
		s.m.logTimeout(id, abs, "fresh diagnostics")
	case len(diags) > 0:
		s.m.logDiagnostics(id, abs, len(diags))
	default:
		s.m.logClean(id, abs)
	}
	return diags, ok, nil
}
